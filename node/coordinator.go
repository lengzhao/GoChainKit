// Package node orchestrates protocol-bound capabilities without concrete formats.
package node

import (
	"context"
	"fmt"
	bodycap "github.com/lengzhao/GoChainKit/cap/body"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
	"time"
)

// CommitLedger validates against a snapshot and commits on the same owner.
type CommitLedger interface {
	core.LedgerReader
	core.Committer
}

type CoordinatorDeps struct {
	Materializer bodycap.Materializer     `json:"materializer,omitempty"`
	Protocol     core.CoordinatorProtocol `json:"protocol"`
	Ledger       CommitLedger             `json:"ledger"`
	Builder      core.BlockBuilder        `json:"builder"`
	Executor     core.Executor            `json:"executor"`
	Pool         core.PoolRemoval         `json:"pool"`
	// Observer optionally counts committed blocks as produced: the host only
	// commits blocks agreed by its consensus engine, which for the built-in
	// engines are local proposals.
	Observer observe.ChainObserver `json:"observer,omitempty"`
}

// Coordinator serializes host operations with a cancellation-aware gate. Backends
// still recheck the parent atomically against writers outside this coordinator.
type Coordinator struct {
	gate chan struct{}
	deps CoordinatorDeps
}

func NewCoordinator(d CoordinatorDeps) (*Coordinator, error) {
	if capability.IsNil(d.Protocol) || capability.IsNil(d.Builder) || capability.IsNil(d.Ledger) || capability.IsNil(d.Executor) || capability.IsNil(d.Pool) {
		return nil, fmt.Errorf("node: all protocol-bound dependencies required")
	}
	if err := core.RequireCompatible(d.Protocol.Protocol(), d.Builder, d.Ledger, d.Executor, d.Pool); err != nil {
		return nil, err
	}
	if d.Ledger.LedgerID() == nil || d.Builder.LedgerID() != d.Ledger.LedgerID() {
		return nil, core.ErrLedgerMismatch
	}
	if d.Materializer != nil {
		if err := core.RequireCompatible(d.Protocol.Protocol(), d.Materializer); err != nil {
			return nil, err
		}
	}
	return &Coordinator{gate: make(chan struct{}, 1), deps: d}, nil
}
func (c *Coordinator) acquire(ctx context.Context) error {
	select {
	case c.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-c.gate
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (c *Coordinator) release() { <-c.gate }
func (c *Coordinator) freeze(ctx context.Context, b core.Block) (core.Block, error) {
	if b == nil || b.ID() == "" {
		return nil, fmt.Errorf("missing block or block ID")
	}
	data, err := c.deps.Protocol.EncodeBlock(b)
	if err != nil {
		return nil, err
	}
	copy, err := c.deps.Protocol.DecodeBlock(data)
	if err != nil {
		return nil, err
	}
	if copy == nil || copy.ID() != b.ID() {
		return nil, fmt.Errorf("block codec changed identity")
	}
	if refs, ok := c.deps.Protocol.(bodycap.References); ok {
		required := true
		if mode, ok := c.deps.Protocol.(bodycap.Requirement); ok {
			required = mode.RequiresMaterialization()
		}
		if required {
			if txs, e := c.deps.Protocol.Transactions(b); e == nil {
				copy, err = refs.Attach(copy, txs)
			} else if c.deps.Materializer != nil {
				copy, err = c.deps.Materializer.Materialize(ctx, copy)
			} else {
				return nil, e
			}
			if err != nil {
				return nil, err
			}
			if copy == nil || copy.ID() != b.ID() {
				return nil, fmt.Errorf("hydration changed identity")
			}
		}
	}
	return copy, nil
}
func (c *Coordinator) Propose(ctx context.Context) (core.Block, error) {
	head, err := c.deps.Ledger.Head(ctx)
	if err != nil {
		return nil, err
	}
	block, _, err := c.deps.Builder.Build(ctx, head)
	if err != nil {
		return nil, err
	}
	return c.freeze(ctx, block)
}
func (c *Coordinator) execute(ctx context.Context, b core.Block) (core.ExecutionResult, error) {
	fail := func(err error) (core.ExecutionResult, error) { return core.ExecutionResult{}, err }
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	head, err := c.deps.Ledger.Head(ctx)
	if err != nil {
		return fail(err)
	}
	parent, err := c.deps.Ledger.Block(ctx, head)
	if err != nil {
		return fail(err)
	}
	if err := c.deps.Protocol.ValidateCandidate(ctx, c.deps.Ledger, parent, b); err != nil {
		return fail(err)
	}
	state, err := c.deps.Ledger.Snapshot(ctx, head)
	if err != nil {
		return fail(err)
	}
	result, runErr := c.deps.Executor.Execute(ctx, state, b)
	closeErr := state.Close()
	if runErr != nil {
		return fail(runErr)
	}
	if closeErr != nil {
		return fail(closeErr)
	}
	if result.Parent != head {
		return fail(core.ErrConflict)
	}
	result.BlockID = b.ID()
	if err := c.deps.Protocol.ValidateBlock(ctx, c.deps.Ledger, parent, b, result); err != nil {
		return fail(err)
	}
	return result, nil
}
func (c *Coordinator) Validate(ctx context.Context, b core.Block) error {
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.release()
	copy, err := c.freeze(ctx, b)
	if err != nil {
		return err
	}
	_, err = c.execute(ctx, copy)
	return err
}
func (c *Coordinator) Commit(ctx context.Context, b core.Block) error {
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.release()
	copy, err := c.freeze(ctx, b)
	if err != nil {
		return err
	}
	result, err := c.execute(ctx, copy)
	if err != nil {
		return err
	}
	txs, err := c.deps.Protocol.Transactions(copy)
	if err != nil {
		return err
	}
	ids := make([]core.ID, len(txs))
	for i, t := range txs {
		if t == nil || t.ID() == "" {
			return fmt.Errorf("empty transaction identity")
		}
		ids[i] = t.ID()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.deps.Ledger.Commit(ctx, result.Parent, copy, result); err != nil {
		return err
	}
	if c.deps.Observer != nil {
		c.deps.Observer.BlockCommitted(observe.SourceProduced)
	}
	// A durable commit is irreversible; finish local maintenance even when the
	// request is canceled, with a separate bounded cleanup budget.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.deps.Pool.Remove(cleanupCtx, ids); err != nil {
		return &core.CommittedError{BlockID: copy.ID(), Cause: err}
	}
	return nil
}

func (c *Coordinator) LedgerID() *core.LedgerIdentity { return c.deps.Ledger.LedgerID() }
