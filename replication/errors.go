package replication

import (
	"context"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
)

func localService(e error) error {
	if e == nil || pureCancellation(e) {
		return e
	}
	return &replicationcap.LocalServiceError{Cause: e}
}
func pureCancellation(e error) bool {
	if e == nil {
		return false
	}
	switch v := e.(type) {
	case *core.CommittedError, *core.TransactionError, *replicationcap.LocalServiceError:
		return false
	case interface{ Unwrap() []error }:
		children := v.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !pureCancellation(child) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return pureCancellation(v.Unwrap())
	}
	return e == context.Canceled || e == context.DeadlineExceeded
}

// Preserve local lookup failures propagated through protocol reference checks.
type supervisedChain struct{ core.ChainStore }

func (s supervisedChain) Head(ctx context.Context) (core.ID, error) {
	id, e := s.ChainStore.Head(ctx)
	if e != nil && !onlyExpected(e, func(e error) bool { return e == core.ErrNotFound }) {
		e = localService(e)
	}
	return id, e
}
func (s supervisedChain) Block(ctx context.Context, id core.ID) (core.Block, error) {
	b, e := s.ChainStore.Block(ctx, id)
	if e != nil && !onlyExpected(e, func(e error) bool { return e == core.ErrNotFound }) {
		e = localService(e)
	}
	return b, e
}
func (s supervisedChain) Receipt(ctx context.Context, id core.ID) (core.Receipt, error) {
	r, e := s.ChainStore.Receipt(ctx, id)
	if e != nil && !onlyExpected(e, func(e error) bool { return e == core.ErrNotFound }) {
		e = localService(e)
	}
	return r, e
}

// Inspect the whole error tree: errors.Is alone would classify a mixed local
// failure plus peer rejection/cancellation as a harmless remote error.
func expectedExecutionError(e error) bool {
	return onlyExpected(e, func(e error) bool {
		if tx, ok := e.(*core.TransactionError); ok {
			return tx.Disposition == core.TransactionRejected || tx.Disposition == core.TransactionDeferred
		}
		// A block whose external dependency (a sharded block's neighbor
		// list) is not available now is retried later; it says nothing
		// about local storage, so the node must not stop on it.
		return e == core.ErrInvalidTransaction || e == core.ErrDeferredTransaction || e == chaincap.ErrDependency || e == context.Canceled || e == context.DeadlineExceeded
	})
}
func expectedCommitError(e error) bool {
	return onlyExpected(e, func(e error) bool {
		_, side := e.(*chaincap.SideBranchError)
		return side || e == chaincap.ErrDependency || e == core.ErrConflict || e == core.ErrAlreadyCommitted || e == context.Canceled || e == context.DeadlineExceeded
	})
}

// expectedAdmissionError accepts side-branch refusals and an unknown parent.
func expectedAdmissionError(e error) bool {
	return onlyExpected(e, func(e error) bool {
		_, side := e.(*chaincap.SideBranchError)
		return side || e == core.ErrNotFound || e == context.Canceled || e == context.DeadlineExceeded
	})
}
func onlyExpected(e error, leaf func(error) bool) bool {
	if e == nil {
		return false
	}
	switch v := e.(type) {
	case *core.CommittedError, *replicationcap.LocalServiceError:
		return false
	case *core.TransactionError:
		return leaf(e)
	case interface{ Unwrap() []error }:
		children := v.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !onlyExpected(child, leaf) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return onlyExpected(v.Unwrap(), leaf)
	}
	return leaf(e)
}

// Keep indexed ancestry available during seal, candidate and block checks.
// A full verifier otherwise decodes up to 2*K-1 bodies per back reference.
func (s supervisedChain) LedgerHeight(ctx context.Context, id core.ID) (uint64, error) {
	idx, ok := s.ChainStore.(chaincap.AncestorIndex)
	if !ok {
		return 0, chaincap.ErrNoHeightIndex
	}
	h, e := idx.LedgerHeight(ctx, id)
	return h, indexLookupError(e)
}
func (s supervisedChain) AncestorAt(ctx context.Context, id core.ID, height uint64) (core.ID, error) {
	idx, ok := s.ChainStore.(chaincap.AncestorIndex)
	if !ok {
		return "", chaincap.ErrNoHeightIndex
	}
	a, e := idx.AncestorAt(ctx, id, height)
	return a, indexLookupError(e)
}
func indexLookupError(e error) error {
	if onlyExpected(e, func(err error) bool { return err == chaincap.ErrNoHeightIndex }) {
		return chaincap.ErrNoHeightIndex
	}
	if e == nil || onlyExpected(e, func(err error) bool { return err == core.ErrNotFound }) {
		return e
	}
	return localService(e)
}
