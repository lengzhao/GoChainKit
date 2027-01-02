package contract

import (
	"context"
	"errors"
	"sync"

	cc "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/vm/cap/host"
	"github.com/lengzhao/vm/cap/objects"
	"github.com/lengzhao/vm/cap/protocol"
	"github.com/lengzhao/vm/cap/state"
)

type objectService struct{}

func (objectService) Bind(_ state.ReadWriter, scope objects.ObjectScope) objects.ObjectSession {
	return &objectSession{scope: scope}
}

type objectSession struct {
	mu     sync.Mutex
	scope  objects.ObjectScope
	err    error
	closed bool
}

func (s *objectSession) Err() error { s.mu.Lock(); defer s.mu.Unlock(); return s.err }
func (s *objectSession) Close()     { s.mu.Lock(); defer s.mu.Unlock(); s.closed = true }
func (s *objectSession) Apply(ctx context.Context, c objects.ObjectCommand) (out objects.ObjectReply, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return out, s.err
	}
	defer func() { s.err = err }()
	stack, _ := ctx.Value(hostStackKey{}).(*hostStack)
	if s.closed || stack == nil || stack.objects == nil {
		return out, &protocol.ExecutionError{Code: objects.CodeObjectFailure, Message: "object host unavailable"}
	}
	r, err := stack.objects.ApplyObject(ctx, cc.ObjectRequest{
		Contract: core.ID(s.scope.Contract), Sender: core.ID(s.scope.Sender),
		ID: c.ID, Op: c.Op, Key: c.Key, Owner: string(c.Owner), Value: c.Value,
		Amount: c.Amount, To: string(c.To), Blocks: c.Blocks,
	})
	if errors.Is(err, cc.ErrRejected) {
		return out, &protocol.ExecutionError{Code: objects.CodeObjectFailure, Message: "object rejected"}
	}
	if err != nil {
		stack.fault = err
		return out, err
	}
	// The VM guest validates field surcharges exactly. Rent is settled once
	// at the enclosing VM boundary, including every synchronous child frame.
	stack.rent += r.Rent
	var extra uint64
	switch c.Op {
	case "get":
		extra = protocol.ReadExtra(len(r.Value))
	case "set":
		extra = protocol.GasFieldInsert
		if r.Found {
			extra = protocol.GasFieldResize
		}
	case "delete":
		if r.Found {
			extra = protocol.GasFieldRemove
		}
	case "destroy":
		extra = protocol.DestroyExtra(r.Fields, r.Names, r.Bytes)
	}
	if err = c.Charge(extra); err != nil {
		return out, err
	}
	out.Balance, out.Expiry = r.Balance, r.Expiry
	out.Exists = r.Exists
	out.Owner = host.Address(r.Owner)
	out.Value = r.Value
	return out, nil
}
