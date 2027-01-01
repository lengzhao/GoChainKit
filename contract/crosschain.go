package contract

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/vm/callcontext"
	capartifact "github.com/lengzhao/vm/cap/artifact"
	capcall "github.com/lengzhao/vm/cap/call"
	caphost "github.com/lengzhao/vm/cap/host"
	capprotocol "github.com/lengzhao/vm/cap/protocol"
	caprunner "github.com/lengzhao/vm/cap/runner"
)

// Cross-chain extension
//
// Contracts import github.com/lengzhao/GoChainKit/contract/crosschain. Its
// functions are cross-contract calls to the reserved address CrossChainAddress,
// which is never a deployable address ("contract_<hex>"). The runner below
// answers them natively from the CrossChain context the chain binds to the
// call (capcontract.CrossChainHost); every other call goes to the vm kernel.
// The vm itself knows nothing about shards.
//
//   - ShardID() uint64, IsNeighbor(uint64) bool: the executing shard and
//     whether a shard is a live neighbor of this block.
//   - IsCrossChain() bool, SourceShard() uint64, MessageID() string: whether
//     the current frame was called by a delivered message (its Sender is
//     capcontract.CrossChainCaller(source)), and that message's identity.
//   - Send(target, contract, gas, function, args...) returns the message ID
//     for an asynchronous VM call. An empty contract uses the sender's
//     address on the target shard. Gas is charged to the
//     sending call at once together with the configured send charge and becomes the
//     target call's budget; unused gas is not refunded. Encoded input above
//     the configured input limit, a non-neighbor target or a host without a context
//     fail the call tree, which discards every queued message with it.
const (
	CrossChainAddress  = "crosschain"
	CrossChainQueryGas = 1_000
	CrossChainSendGas  = capcontract.DefaultCrossSendGas
	CrossChainMaxInput = capcontract.DefaultCrossMaxInput
)

const runnerPlugin = "contract/vm/runner"

func init() { pluginkit.Register(runnerPlugin, newRunner) }

type crossKey struct{}

// withCrossChain binds x to every frame of one top-level call.
func withCrossChain(ctx context.Context, host capcontract.Host) context.Context {
	if h, ok := host.(capcontract.CrossChainHost); ok {
		if x := h.CrossChain(); x != nil {
			return context.WithValue(ctx, crossKey{}, x)
		}
	}
	return ctx
}

type sendPolicy struct {
	Base     uint64 `json:"crossSendGas"`
	PerByte  uint64 `json:"crossByteGas"`
	MaxInput uint64 `json:"crossMaxInput"`
}

// The VM graph owns inner and stops it once, even under nested wrappers.
type runner struct {
	inner  caprunner.Runner
	policy sendPolicy
}

func newRunner(c sendPolicy, d struct {
	Inner caprunner.Runner `json:"inner"`
}) (caprunner.Runner, error) {
	if d.Inner == nil {
		return nil, fmt.Errorf("contract runner: inner runner required")
	}
	if c.Base == 0 {
		c.Base = CrossChainSendGas
	}
	if c.MaxInput == 0 {
		c.MaxInput = CrossChainMaxInput
	}
	return &runner{inner: d.Inner, policy: c}, nil
}

// Run wraps one frame: calls to CrossChainAddress are answered here, all
// others go to the kernel's frame caller. Events the guest flushes with an
// answered call are kept and handed on in order, so none is lost.
func (r *runner) Run(ctx context.Context, a *capartifact.Artifact, req caprunner.CallRequest) (*caprunner.CallResult, error) {
	parent, ok := capcall.ContractCallerFromContext(ctx)
	if !ok {
		return r.inner.Run(ctx, a, req)
	}
	x, _ := ctx.Value(crossKey{}).(capcontract.CrossChain)
	stack, _ := ctx.Value(hostStackKey{}).(*hostStack)
	if stack != nil {
		stack.depth++
		defer func() { stack.depth-- }()
	}
	f := &crossFrame{policy: r.policy, readOnly: viewMethod(a, req.Function), parent: parent, x: x, stack: stack}
	f.contract = core.ID(callcontext.FrameAddress(ctx))
	if cc, ok := callcontext.CallContextFrom(ctx); ok && cc != nil {
		if cc.GasLimit != nil {
			f.limit = *cc.GasLimit
		}
		if cc.Sender != nil {
			f.sender = core.ID(*cc.Sender)
		}
	}
	if stack != nil && stack.assets != nil {
		if !stack.assets.EnterVM(f.contract) {
			stack.failed = true
			return nil, crossError("invalid, recursive or too deep contract call")
		}
		defer stack.assets.LeaveVM()
	}
	res, err := r.inner.Run(capcall.WithContractCaller(ctx, f), a, req)
	// The VM host protocol drops child results on error. Retain the
	// cumulative floor for this frame only. Successful children are already
	// included in the guest count and must not be added a second time.
	if f.floor > 0 {
		if res == nil && err != nil {
			res = &caprunner.CallResult{}
		}
		if res != nil {
			res.GasConsumed = max(res.GasConsumed, f.floor)
		}
	}
	if res != nil && len(f.pending) != 0 {
		res.Events = append(f.pending, res.Events...)
	}
	return res, err
}

func viewMethod(a *capartifact.Artifact, name string) bool {
	for _, fn := range a.ABI.Functions {
		if fn.Name == name {
			return fn.View
		}
	}
	return false
}

type crossFrame struct {
	policy   sendPolicy
	readOnly bool
	stack    *hostStack
	limit    uint64
	floor    uint64
	parent   capcall.ContractCaller
	x        capcontract.CrossChain
	contract core.ID
	sender   core.ID
	pending  []caphost.Event
}

func crossError(format string, a ...any) error {
	return &capprotocol.ExecutionError{Code: capcall.CodeCallFailure, Message: "crosschain: " + fmt.Sprintf(format, a...)}
}

func (f *crossFrame) Call(ctx context.Context, req capcall.CrossCallRequest) (*caprunner.CallResult, error) {
	// Native and shard routes bypass the VM's child dispatcher.
	if f.readOnly && (len(req.Events) > 0 || strings.HasPrefix(req.Address, "go:") || req.Address == capcontract.AssetAddress && req.Function != "BalanceOf" && req.Function != "ObjectBalanceOf" || req.Address == CrossChainAddress && req.Function == "Send") {
		if f.stack != nil {
			f.stack.failed = true
		}
		return nil, crossError("read-only frame violation")
	}
	if req.Address == capcontract.AssetAddress {
		return f.nativeCall(ctx, req, 6)
	}
	if raw, ok := strings.CutPrefix(req.Address, "go:"); ok {
		id, err := strconv.ParseUint(raw, 10, 8)
		if err != nil || strconv.FormatUint(id, 10) != raw || id == 0 {
			return nil, crossError("invalid native address")
		}
		return f.nativeCall(ctx, req, byte(id))
	}
	if req.Address != CrossChainAddress {
		if len(f.pending) != 0 {
			req.Events = append(f.pending, req.Events...)
			f.pending = nil
		}
		return f.parent.Call(ctx, req)
	}
	f.pending = append(f.pending, req.Events...)
	x := f.x
	if x == nil {
		x = plainChain{}
	}
	arg := func(i int, out any) error {
		if i >= len(req.Args) {
			return crossError("%s: missing argument %d", req.Function, i)
		}
		if err := codec.DecodeValue(req.Args[i], out); err != nil {
			return crossError("%s: argument %d: %v", req.Function, i, err)
		}
		return nil
	}
	exact := func(n int) error {
		if len(req.Args) != n {
			return crossError("%s takes %d arguments", req.Function, n)
		}
		return nil
	}
	var (
		value any
		gas   uint64 = CrossChainQueryGas
	)
	source, id, inbound := x.Inbound()
	inbound = inbound && f.sender == capcontract.CrossChainCaller(source)
	switch req.Function {
	case "ShardID":
		if err := exact(0); err != nil {
			return nil, err
		}
		value = x.Shard()
	case "IsNeighbor":
		var target uint64
		if err := exact(1); err != nil {
			return nil, err
		}
		if err := arg(0, &target); err != nil {
			return nil, err
		}
		value = x.Neighbor(target)
	case "IsCrossChain":
		if err := exact(0); err != nil {
			return nil, err
		}
		value = inbound
	case "SourceContract":
		if err := exact(0); err != nil {
			return nil, err
		}
		value = ""
		if inbound {
			value = string(x.SourceContract())
		}
	case "SourceShard":
		if err := exact(0); err != nil {
			return nil, err
		}
		if !inbound {
			source = 0
		}
		value = source
	case "MessageID":
		if err := exact(0); err != nil {
			return nil, err
		}
		value = ""
		if inbound {
			value = hex.EncodeToString(id[:])
		}
	case "Send":
		var (
			target, budget        uint64
			function, destination string
		)
		if len(req.Args) < 4 {
			return nil, crossError("Send takes a target, contract, gas, a function and its arguments")
		}
		if err := arg(0, &target); err != nil {
			return nil, err
		}
		if err := arg(1, &destination); err != nil {
			return nil, err
		}
		if err := arg(2, &budget); err != nil {
			return nil, err
		}
		if err := arg(3, &function); err != nil {
			return nil, err
		}
		if function == "" || budget == 0 {
			return nil, crossError("Send needs a function and a positive gas budget")
		}
		args := append([]capprotocol.Value{}, req.Args[4:]...)
		input, err := wirecodec.Marshal(codec.Call{Function: function, Args: args})
		if err != nil || uint64(len(input)) > f.policy.MaxInput {
			return nil, crossError("Send input exceeds %d bytes", f.policy.MaxInput)
		}
		if f.contract == "" {
			return nil, crossError("Send outside a contract")
		}

		// Check both additions and the multiplication before staging a message.
		size := uint64(len(input))
		if budget > ^uint64(0)-f.policy.Base || (size != 0 && f.policy.PerByte > (^uint64(0)-f.policy.Base-budget)/size) {
			return nil, crossError("Send gas overflows")
		}
		sent, err := x.Send(f.contract, core.ID(destination), target, budget, input)
		if err != nil {
			return nil, crossError("%v", err)
		}
		gas, value = f.policy.Base+size*f.policy.PerByte+budget, hex.EncodeToString(sent[:])
	default:
		return nil, crossError("unknown function %q", req.Function)
	}
	values, err := capprotocol.EncodeValues([]any{value}, nil)
	if err != nil {
		return nil, err
	}
	if req.ExpectedReturnType != nil {
		if err := capprotocol.CheckType(values[0].Type, *req.ExpectedReturnType); err != nil {
			return nil, crossError("%s: %v", req.Function, err)
		}
	}
	return &caprunner.CallResult{Data: values[0].Data, Type: values[0].Type, GasConsumed: gas}, nil
}

var _ capcall.ContractCaller = (*crossFrame)(nil)

// plainChain is the context of a chain without shards: shard 0, no
// neighbors, no messages.
type plainChain struct{}

func (plainChain) SourceContract() core.ID           { return "" }
func (plainChain) Shard() uint64                     { return 0 }
func (plainChain) Neighbor(uint64) bool              { return false }
func (plainChain) Inbound() (uint64, [32]byte, bool) { return 0, [32]byte{}, false }
func (plainChain) Send(core.ID, core.ID, uint64, uint64, []byte) ([32]byte, error) {
	return [32]byte{}, fmt.Errorf("no cross-chain context on this chain")
}
