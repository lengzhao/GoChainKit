package account

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/system"
)

// GoContract is trusted node code. Only its registered methods are exposed.
// Version must change whenever consensus-visible behaviour changes.
type GoContract struct {
	ID      system.SystemContract
	Version string
	Methods map[string]GoMethod
}
type GoMethod struct {
	Gas       uint64
	Run       func(*GoContext, []string) (string, error)
	typed     func(*GoContext, capcontract.Arguments) (any, error)
	signature string
	builtin   bool
	policy    system.Policy
	entry     entry
}
type goSpec struct {
	Version string
	Gas     map[string]uint64
	ABI     map[string]string
}

func registerGo(list []GoContract) (map[asset.Address]map[string]GoMethod, map[uint8]goSpec, error) {
	table := make(map[asset.Address]map[string]GoMethod)
	specs := make(map[uint8]goSpec)
	// Bind built-in and user-supplied methods through one immutable directory.
	builtins := make(map[system.SystemContract]GoContract)
	system.VisitMethods(func(id system.SystemContract, name string, gas uint64, policy system.Policy) {
		d := builtins[id]
		if d.Methods == nil {
			d = GoContract{ID: id, Version: "1", Methods: map[string]GoMethod{}}
		}
		m := builtinMethod(name, gas, policy)
		m.signature = fmt.Sprintf("system/%d", policy)
		d.Methods[name] = m
		builtins[id] = d
	})
	all := make([]GoContract, 0, len(list)+len(builtins))
	for _, d := range builtins {
		all = append(all, d)
	}
	for _, d := range list {
		if d.ID <= system.ContractManager {
			return nil, nil, fmt.Errorf("reserved contract id %d", d.ID)
		}
		all = append(all, d)
	}
	for _, d := range all {
		addr := d.ID.Address()
		if d.Version == "" || len(d.Methods) == 0 || table[addr] != nil {
			return nil, nil, fmt.Errorf("invalid or duplicate native contract %d", d.ID)
		}
		names := make([]string, 0, len(d.Methods))
		spec := goSpec{d.Version, map[string]uint64{}, map[string]string{}}
		table[addr] = make(map[string]GoMethod)
		for name, m := range d.Methods {
			if m.Gas == 0 || !m.builtin && (m.Run == nil) == (m.typed == nil) {
				return nil, nil, fmt.Errorf("invalid native method %q", name)
			}
			if m.Run != nil {
				m.typed = stringMethod(m.Run)
			}
			switch {
			case m.policy.Has(system.Deployment):
				m.entry = deployEntry
			case !m.builtin:
				m.entry = goEntry
			}
			names = append(names, name)
			table[addr][name] = m
			spec.Gas[name] = m.Gas
			spec.ABI[name] = m.signature
		}
		if err := capcontract.CheckMethods(names); err != nil {
			return nil, nil, err
		}
		specs[uint8(d.ID)] = spec
	}
	return table, specs, nil
}

// GoContext is valid only for the duration of Run. No backing journal or
// original signer is exposed to the contract.
type GoContext struct {
	ctx             context.Context
	host            *host
	caller, address asset.Address
	gas, used       uint64
}

func (g *GoContext) Caller() asset.Address  { return g.caller }
func (g *GoContext) Address() asset.Address { return g.address }
func (g *GoContext) key(k string) string    { return "contract/go/" + string(g.address[:]) + "/" + k }
func (g *GoContext) Get(k string) ([]byte, bool, error) {
	v, ok, err := g.host.state.Get(g.ctx, g.key(k))
	return bytes.Clone(v), ok, g.storage(err)
}
func (g *GoContext) Set(k string, v []byte) error {
	return g.storage(g.host.state.Set(g.ctx, g.key(k), bytes.Clone(v)))
}
func (g *GoContext) Delete(k string) error { return g.storage(g.host.state.Delete(g.ctx, g.key(k))) }
func (g *GoContext) storage(err error) error {
	if err != nil {
		g.host.failed = true
		if !errors.Is(err, errReadOnly) {
			g.host.fault = err
		}
	}
	return err
}
func (g *GoContext) Charge(n uint64) error {
	if n > g.gas-g.used {
		g.used = g.gas
		g.host.exhausted = true
		g.host.failed = true
		return capcontract.ErrRejected
	}
	g.used += n
	return nil
}

// Call passes Go arguments by value in-process. VM calls cross the ABI.
func (g *GoContext) Call(to asset.Address, method string, args ...string) (value string, err error) {
	values := make([]any, len(args))
	for i := range args {
		values[i] = args[i]
	}
	return CallAs[string](g, to, method, values...)
}

func (h *host) enter(a asset.Address) bool {
	maxDepth := 8
	if h.contracts != nil && h.contracts.depth > 0 {
		maxDepth = h.contracts.depth
	}
	if len(h.stack) >= maxDepth || slices.Contains(h.stack, a) {
		h.failed = true
		return false
	}
	h.stack = append(h.stack, a)
	return true
}
func (h *host) LeaveVM() { h.stack = h.stack[:len(h.stack)-1] }
func (h *host) EnterVM(id core.ID) bool {
	a, err := ContractAddress(id)
	return err == nil && !system.Reserved(a) && h.enter(a)
}
func (h *host) NativeCall(ctx context.Context, from core.ID, id byte, method string, args capcontract.Arguments, budget uint64) (any, uint64, error) {
	caller, err := ContractAddress(from)
	if err != nil || len(h.stack) == 0 || h.stack[len(h.stack)-1] != caller {
		return "", 0, capcontract.ErrRejected
	}
	return h.goCall(ctx, caller, system.SystemContract(id).Address(), method, args, budget)
}

func (h *host) goCall(ctx context.Context, from, to asset.Address, method string, args capcontract.Arguments, budget uint64) (value any, used uint64, err error) {
	if !h.enter(to) {
		return "", 0, capcontract.ErrRejected
	}
	defer h.LeaveVM()
	defer func() {
		if err != nil {
			h.failed = true
		}
	}()
	g := &GoContext{ctx: ctx, host: h, caller: from, address: to, gas: budget}
	value, err = h.contracts.directory.invoke(g, method, args)
	if err != nil || h.failed {
		return nil, g.used, capcontract.ErrRejected
	}
	return value, g.used, nil
}

func (h *host) runGo(ctx context.Context, input []byte, r *Receipt) error {
	call := h.invocation
	decoded, err := codec.DecodeArgs(input)
	if err != nil {
		r.Status = StatusRevert
		r.GasUsed = 1
		return nil
	}
	value, used, err := h.goCall(ctx, call.Caller(), call.Address(), call.Method, codec.Arguments(decoded.Args), call.GasLimit)
	r.GasUsed = max(1, used)
	if h.fault != nil {
		return h.fault
	}
	if h.exhausted {
		r.Status = StatusOutOfGas
		r.GasUsed = call.GasLimit
		return nil
	}
	if err != nil || h.failed {
		r.Status = StatusRevert
		return nil
	}
	r.Contract = string(ContractID(call.Contract))
	r.Output, err = codec.EncodeOutput(value)
	if err != nil {
		r.Status = StatusRevert
		return nil
	}
	return err
}
