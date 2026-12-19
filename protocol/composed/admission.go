package composed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// CheckAdmission classifies one transaction against head for pool admission.
// Engines implementing model.Admitter answer directly; otherwise the single
// transaction is executed by the model alone, without currency credit or a
// state commitment, and its disposition is reported. The context describes a
// next block at the local clock; it carries no consensus fields, so admission
// never depends on whether this node may propose.
func (p *Protocol) CheckAdmission(ctx context.Context, history core.ChainStore, head core.Block, state core.StateReader, t core.Transaction) (core.Admission, error) {
	if err := ctx.Err(); err != nil {
		return core.Admission{}, err
	}
	if t == nil || t.ID() == "" || head == nil || state == nil {
		return core.Admission{}, fmt.Errorf("admission requires transaction, head and state")
	}
	if err := p.engine.ValidateTransaction(ctx, t); err != nil {
		if errors.Is(err, core.ErrInvalidTransaction) {
			return core.Admission{}, err
		}
		return core.Admission{}, fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
	}
	contextual, useContext := p.contextual()
	var execution model.ExecutionContext
	if useContext {
		if history == nil {
			return core.Admission{}, fmt.Errorf("contextual admission requires history")
		}
		next, err := p.admissionContext(head, history)
		if err != nil {
			return core.Admission{}, err
		}
		execution = next
	}
	if admitter, ok := p.engine.(model.Admitter); ok {
		return admitter.CheckAdmission(ctx, state, t, execution)
	}
	var err error
	if useContext {
		_, err = contextual.ExecuteInContext(ctx, state, []core.Transaction{t}, execution)
	} else {
		_, err = p.engine.Execute(ctx, state, []core.Transaction{t})
	}
	return dispositionAdmission(t, err)
}

// dispositionAdmission maps a single-transaction trial result to admission:
// Deferred is admitted as deferred; Rejected and other failures propagate.
func dispositionAdmission(t core.Transaction, err error) (core.Admission, error) {
	var disposition *core.TransactionError
	if errors.As(err, &disposition) && disposition != nil && disposition.TransactionID == t.ID() && disposition.Disposition == core.TransactionDeferred {
		return core.Admission{Deferred: true}, nil
	}
	return core.Admission{}, err
}

func (p *Protocol) admissionContext(head core.Block, history core.ChainStore) (executionContext, error) {
	parent, err := Unwrap(head)
	if err != nil {
		return executionContext{}, err
	}
	if parent.Header.Height == math.MaxUint64 || !bytes.Equal(parent.Header.Binding, p.binding) {
		return executionContext{}, fmt.Errorf("invalid admission head")
	}
	parent.Proof = nil
	stableParent, err := Wrap(parent)
	if err != nil {
		return executionContext{}, err
	}
	next := Envelope{Header: Header{Version: 1, Binding: bytes.Clone(p.binding), Parent: []byte(head.ID()), Height: parent.Header.Height + 1, Timestamp: p.cfg.Clock().Unix(), Producer: bytes.Clone(p.cfg.Producer)}}
	if next.Header.Timestamp <= parent.Header.Timestamp {
		next.Header.Timestamp = parent.Header.Timestamp + 1
	}
	if p.genesis.Header.Version == ShardHeaderVersion {
		next.Header.Version = ShardHeaderVersion

		next.Header.Producer = nil
		if err := p.restoreShard(&next.Header); err != nil {
			return executionContext{}, err
		}
	}
	candidate, err := Wrap(next)
	if err != nil {
		return executionContext{}, err
	}
	out := executionContext{parent: stableParent, candidate: candidate, history: executionHistory{chain: readOnlyHistory{history}, parent: head.ID()}, protocol: p}
	// Pools see the next block's layout and slot, never its neighbor credits.
	if p.cfg.Shard != nil {
		l, slot, err := p.layoutAt(next.Header.Height)
		if err != nil {
			return executionContext{}, err
		}
		out.block = &shardcap.Block{Layout: l, Slot: slot}
	}
	return out, nil
}

var _ core.AdmissionChecker = (*Protocol)(nil)
