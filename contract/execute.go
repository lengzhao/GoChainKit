package contract

import (
	"context"
	"errors"
	"fmt"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	capcall "github.com/lengzhao/vm/cap/call"
	capexecution "github.com/lengzhao/vm/cap/execution"
	caphost "github.com/lengzhao/vm/cap/host"
	capobjects "github.com/lengzhao/vm/cap/objects"
	capprotocol "github.com/lengzhao/vm/cap/protocol"
	capvmstate "github.com/lengzhao/vm/cap/state"
)

// EventKind prefixes every event this runtime emits; Data is the canonical
// JSON object {"name":...,"fields":{...}} with sorted field keys.
const EventKind = "vm/"

// Execute runs one top-level call. Request.Contract is the vm address,
// Request.Caller the authenticated sender, Request.Code (optional) the expected
// artifact digest. Input is EncodeArgs with an explicit Method, or EncodeCall
// for a self-contained cross-shard request. Request.Budget is the gas
// limit. Contract failures return Revert/OutOfGas with this invocation's state
// and events discarded; local faults (timeouts, cancellation, storage, runner
// infrastructure) return an error and also leave the journal unchanged.
func (r *Runtime) Execute(ctx context.Context, req capcontract.Request, host capcontract.Host) (capcontract.Result, error) {
	if host == nil || host.State() == nil {
		return capcontract.Result{}, errors.New("contract: host with state required")
	}
	j := host.State()
	var in codec.Call
	var err error
	if req.Method == "" {
		in, err = codec.DecodeCall(req.Input)
	} else {
		in, err = codec.DecodeArgs(req.Input)
		in.Function = req.Method
	}
	if err != nil || !capcontract.ValidMethod(in.Function) || req.Contract == "" {
		return capcontract.Result{Status: capcontract.Revert}, nil
	}
	if req.Budget == 0 {
		return capcontract.Result{Status: capcontract.OutOfGas}, nil
	}
	cp, err := j.Checkpoint(ctx)
	if err != nil {
		return capcontract.Result{}, err
	}
	stack := &hostStack{limit: r.maxDepth}
	stack.source, _ = host.(sourceHost)
	stack.objects, _ = host.(capcontract.ObjectHost)
	stack.assets, _ = host.(capcontract.NativeHost)
	ctx = context.WithValue(ctx, hostStackKey{}, stack)
	result, err := r.run(withCrossChain(withState(ctx, j), host), req, in, host)
	budget := min(req.Budget, r.maxGas)
	if stack.rent > budget-result.Used {
		result = capcontract.Result{Status: capcontract.OutOfGas, Used: budget}
	} else {
		result.Used += stack.rent
	}
	if stack.fault != nil {
		err = stack.fault
	}
	if stack.failed && result.Status == capcontract.Success {
		result.Status = capcontract.Revert
		result.Output = nil
	}
	if err != nil || result.Status != capcontract.Success {
		if rerr := j.Revert(ctx, cp); rerr != nil {
			return capcontract.Result{}, errors.Join(err, rerr)
		}
		return result, err
	}
	return result, j.Release(ctx, cp)
}

func (r *Runtime) run(ctx context.Context, req capcontract.Request, in codec.Call, host capcontract.Host) (capcontract.Result, error) {
	address := string(req.Contract)
	stack, _ := ctx.Value(hostStackKey{}).(*hostStack)
	query := stack != nil && stack.source != nil && stack.source.SourceQuery()
	if req.Code != "" || query {
		c, err := r.code.Get(ctx, address)
		if err != nil {
			return classify(nil, err, req.Budget)
		}
		if c == nil || c.Artifact == nil || c.Address != address {
			return capcontract.Result{}, errors.New("contract: invalid reader binding")
		}
		if query && c.Deployment == nil && !viewMethod(c.Artifact, in.Function) {
			return capcontract.Result{Status: capcontract.Revert}, nil
		}
		if req.Code != "" && c.ManifestSHA256 != string(req.Code) {
			return capcontract.Result{Status: capcontract.Revert}, nil
		}
	}
	gas := min(req.Budget, r.maxGas)
	sender := caphost.Address(req.Caller)
	cc := &caphost.CallContext{GasLimit: &gas, Sender: &sender}
	if ec := host.Context(); ec != nil {
		if h, ok := ec.(model.HeightContext); ok {
			height := h.Height()
			cc.BlockHeight = &height
		}
		if t, ok := ec.(model.TimestampContext); ok && t.Timestamp() >= 0 {
			ts := uint64(t.Timestamp())
			cc.BlockTime = &ts
		}
	}
	args := make([]any, len(in.Args))
	for i, v := range in.Args {
		args[i] = v
	}
	out, err := r.exec.ExecuteTransaction(ctx, capexecution.ExecutionRequest{Address: address, Function: in.Function, Args: args, CallContext: cc}, journalState{host.State()})
	result, err := classify(out, err, gas)
	if err != nil || result.Status != capcontract.Success {
		return result, err
	}
	result.Output = out.Data
	for _, e := range out.Events {
		data, err := wirecodec.Marshal(struct {
			Name   string         `json:"name"`
			Fields map[string]any `json:"fields"`
		}{e.Name, e.Fields})
		if err != nil {
			return capcontract.Result{}, fmt.Errorf("contract: encode event: %w", err)
		}
		if err := host.Emit(ctx, capcontract.Event{Kind: EventKind + e.Name, Data: data}); err != nil {
			return capcontract.Result{}, err
		}
	}
	return result, nil
}

// classify maps vm outcomes to agreed results. It mirrors the vm's own
// transaction-failure rule (plugins/batch): only explicit contract-level codes,
// with no infrastructure fault joined or wrapped beneath them, are agreed
// failures. Everything else is a local fault and must not become chain data.
func classify(out *capexecution.ExecuteResult, err error, budget uint64) (capcontract.Result, error) {
	used := uint64(0)
	if out != nil {
		used = min(out.GasConsumed, budget)
	}
	if err == nil {
		if out == nil {
			return capcontract.Result{}, errors.New("contract: vm returned no result")
		}
		return capcontract.Result{Status: capcontract.Success, Used: used}, nil
	}
	if !agreedFailure(err) {
		return capcontract.Result{}, err
	}
	var e *capprotocol.ExecutionError
	if errors.As(err, &e) && e.Code == capprotocol.CodeGasLimitExceeded {
		return capcontract.Result{Status: capcontract.OutOfGas, Used: budget}, nil
	}
	return capcontract.Result{Status: capcontract.Revert, Used: used}, nil
}

func agreedFailure(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if !agreedFailure(child) {
				return false
			}
		}
		return true
	}
	if e, ok := err.(*capprotocol.ExecutionError); ok {
		switch e.Code {
		case capprotocol.CodeUnsupportedType, capprotocol.CodeInvalidEncoding, capprotocol.CodeCodecLimitExceeded,
			capobjects.CodeObjectFailure, capprotocol.CodeInvalidRequest, capprotocol.CodeInvalidArguments,
			capprotocol.CodeUnknownFunction, capprotocol.CodeContractError, capprotocol.CodeContractPanic,
			capprotocol.CodeGasLimitExceeded, capprotocol.CodeInvalidResult, capcall.CodeCallDepth, capcall.CodeReentrancy:
			return !fatalCause(e.Cause)
		case capcall.CodeCallFailure:
			return e.Cause == nil || agreedFailure(e.Cause)
		}
		return false
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return agreedFailure(wrapped.Unwrap())
	}
	return false
}

func fatalCause(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch e := err.(type) {
	case *capprotocol.ExecutionError:
		return !agreedFailure(e)
	case interface{ Unwrap() []error }:
		return !agreedFailure(err)
	case interface{ Unwrap() error }:
		return fatalCause(e.Unwrap())
	}
	return false // diagnostic causes beneath a classified contract error
}

// journalState adapts the chain journal to the vm state interface. Keys are
// namespaced per contract; addresses are "contract_<hex>" and never contain "/".
type journalState struct{ j capstate.Journal }

func stateKeyOf(k capvmstate.StateKey) string {
	return statePrefix + string(k.Contract) + "/" + k.Key
}

func (s journalState) Get(ctx context.Context, k capvmstate.StateKey) ([]byte, bool, error) {
	return s.j.Get(ctx, stateKeyOf(k))
}
func (s journalState) Set(ctx context.Context, k capvmstate.StateKey, v []byte) error {
	return s.j.Set(ctx, stateKeyOf(k), v)
}
func (s journalState) Delete(ctx context.Context, k capvmstate.StateKey) error {
	return s.j.Delete(ctx, stateKeyOf(k))
}
