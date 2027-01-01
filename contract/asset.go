package contract

import (
	"context"

	"github.com/lengzhao/GoChainKit/cap/contract"
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	capcall "github.com/lengzhao/vm/cap/call"
	capprotocol "github.com/lengzhao/vm/cap/protocol"
	caprunner "github.com/lengzhao/vm/cap/runner"
)

type hostStackKey struct{}

// One synchronous call tree shares the same root context across VM frames.
type hostStack struct {
	source sourceHost
	bound  map[string]string

	objects      contract.ObjectHost
	rent         uint64
	assets       contract.NativeHost
	depth, limit int
	failed       bool
	fault        error
}

func (f *crossFrame) nativeCall(ctx context.Context, req capcall.CrossCallRequest, id byte) (out *caprunner.CallResult, err error) {
	s := f.stack
	if s == nil || s.assets == nil {
		return nil, crossError("asset host unavailable")
	}
	defer func() {
		if err != nil {
			s.failed = true
		}
	}()
	if s.depth >= s.limit {
		return nil, crossError("maximum call depth exceeded")
	}
	if req.GasConsumed >= f.limit {
		return nil, &capprotocol.ExecutionError{Code: capprotocol.CodeGasLimitExceeded, Message: "native gas exhausted"}
	}
	if !contract.ValidMethod(req.Function) || len(req.Args) > 64 {
		return nil, crossError("invalid argument count")
	}
	args := codec.Arguments(req.Args)
	value, used, err := s.assets.NativeCall(ctx, f.contract, id, req.Function, args, f.limit-req.GasConsumed)
	if used > f.limit-req.GasConsumed {
		return nil, &capprotocol.ExecutionError{Code: capprotocol.CodeGasLimitExceeded, Message: "native gas exceeded"}
	}
	f.floor = req.GasConsumed + used
	if err != nil {
		if err != contract.ErrRejected {
			s.fault = err
		}
		return nil, crossError("native call rejected")
	}
	values, err := capprotocol.EncodeValues([]any{value}, nil)
	if err != nil {
		return nil, err
	}
	v := values[0]
	if req.ExpectedReturnType != nil && capprotocol.CheckType(v.Type, *req.ExpectedReturnType) != nil {
		return nil, crossError("native return type")
	}
	f.pending = append(f.pending, req.Events...)
	return &caprunner.CallResult{Data: v.Data, Type: v.Type, GasConsumed: used}, nil
}
