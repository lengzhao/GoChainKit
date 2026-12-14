package neighbor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/observe"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
)

// Linked rollback (consensus.md §6.2, protocol.md 联动回滚示例). When a
// neighbor replaces the branch this shard references, the local blocks from
// the first affected slot r+K on are invalid. The rollback worker moves the
// head back to the last valid ancestor in one atomic ledger write that also
// deletes the invalid blocks, and returns their user transactions to the
// pool. Rebuilding is ordinary production: the old position needs a timeout
// certificate and a higher view, so no member re-signs a position and the
// signing records (sealer slot, vote lock) are never rolled back.
//
// The check is level-triggered: it compares the head's references with the
// current neighbor view, so duplicate, reordered or lost notifications and
// a crash at any point only delay it. Neighbor views and the ledger are both
// durable, which is the persisted rollback progress.

// ErrFinalityConflict reports that a neighbor replaced a block this shard
// already finalized on: some shard broke its fault bound (consensus.md §6.2
// SafetyHalt). The ledger is left untouched.
var ErrFinalityConflict = errors.New("linked rollback would drop a finalized block")

// RewindLedger is the ledger side of the rollback.
type RewindLedger interface {
	core.ChainStore
	chaincap.Rewinder
}

// RollbackProtocol finds stale blocks and their parents.
type RollbackProtocol interface {
	shardcap.Revalidator
	Parent(core.Block) (core.ID, error)
	Transactions(core.Block) ([]core.Transaction, error)
}

// Rewind runs one rollback check on l: when the head depends on a replaced
// neighbor branch, the head moves to the parent of the lowest stale block.
// The returned change is empty (OldHead == NewHead) when nothing is stale.
// Missing neighbor data wraps shardcap.ErrUnavailable: check again later.
func Rewind(ctx context.Context, p RollbackProtocol, l RewindLedger) (chaincap.BranchChange, error) {
	head, e := l.Head(ctx)
	if e != nil {
		return chaincap.BranchChange{}, e
	}
	none := chaincap.BranchChange{OldHead: head, NewHead: head}
	stale, e := p.Stale(ctx, l, head)
	if e != nil || stale == "" {
		return none, e
	}
	b, e := l.Block(ctx, stale)
	if e != nil {
		return none, e
	}
	parent, e := p.Parent(b)
	if e != nil {
		return none, e
	}
	change, e := l.Rewind(ctx, parent)
	if errors.Is(e, chaincap.ErrBelowFinality) {
		return none, fmt.Errorf("%w: block %x: %v", ErrFinalityConflict, []byte(stale), e)
	}
	return change, e
}

// Displaced returns the user transactions of the detached blocks, oldest
// block first, for re-admission (fill blocks carry none).
func Displaced(p RollbackProtocol, change chaincap.BranchChange) ([]core.Transaction, error) {
	var out []core.Transaction
	for i := len(change.Detached) - 1; i >= 0; i-- {
		txs, e := p.Transactions(change.Detached[i])
		if e != nil {
			return nil, e
		}
		out = append(out, txs...)
	}
	return out, nil
}

func init() { pluginkit.Register("replication/neighbor/rollback", NewRollback) }

// RollbackConfig sets the check period (default 200ms).
type RollbackConfig struct {
	Interval string `json:"interval,omitempty"`
}

// RollbackDeps: the sharded protocol, the branch ledger, the pool that
// takes back displaced transactions and an optional observer of rewinds.
type RollbackDeps struct {
	Protocol RollbackProtocol      `json:"protocol"`
	Ledger   RewindLedger          `json:"ledger"`
	Pool     core.Mempool          `json:"pool"`
	Observer observe.ChainObserver `json:"observer,omitempty"`
}

// RollbackStats counts rewinds.
type RollbackStats struct {
	Rewinds  uint64
	Detached uint64 // blocks detached in total
	Deepest  int    // most blocks detached by one rewind
	// Halted is set once a rewind would drop a finalized block.
	Halted string
}

// Rollback is the node worker running Rewind periodically.
type Rollback struct {
	d        RollbackDeps
	interval time.Duration
	mu       sync.Mutex
	stats    RollbackStats
}

func NewRollback(c RollbackConfig, d RollbackDeps) (*Rollback, error) {
	if d.Protocol == nil || d.Ledger == nil || d.Pool == nil {
		return nil, fmt.Errorf("neighbor rollback: protocol, ledger and pool required")
	}
	interval, e := duration(c.Interval, 200*time.Millisecond)
	if e != nil {
		return nil, e
	}
	return &Rollback{d: d, interval: interval}, nil
}

// Check runs one rollback and re-admits the displaced transactions.
func (r *Rollback) Check(ctx context.Context) (chaincap.BranchChange, error) {
	change, e := Rewind(ctx, r.d.Protocol, r.d.Ledger)
	if errors.Is(e, ErrFinalityConflict) {
		r.mu.Lock()
		r.stats.Halted = e.Error()
		r.mu.Unlock()
	}
	if e != nil || len(change.Detached) == 0 {
		return change, e
	}
	r.mu.Lock()
	r.stats.Rewinds++
	r.stats.Detached += uint64(len(change.Detached))
	r.stats.Deepest = max(r.stats.Deepest, len(change.Detached))
	r.mu.Unlock()
	if r.d.Observer != nil {
		r.d.Observer.Reorg(len(change.Detached))
	}
	txs, e := Displaced(r.d.Protocol, change)
	if e != nil {
		return change, e
	}
	// Best effort like the importer: a transaction the pool refuses (full,
	// or no longer valid on the rewound state) is resubmitted by its wallet.
	for _, t := range txs {
		if e := r.d.Pool.Add(ctx, t); e != nil && !errors.Is(e, core.ErrFull) && !errors.Is(e, core.ErrInvalidTransaction) && !errors.Is(e, core.ErrAlreadyCommitted) {
			return change, e
		}
	}
	return change, nil
}

// Stats returns a snapshot of the counters.
func (r *Rollback) Stats() RollbackStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

// Run checks every interval until ctx ends. Waiting for neighbor data and a
// head that moved meanwhile are retried. After a finality conflict the
// worker stops rewinding and the node keeps serving reads; the halted
// neighbor view stops production and votes (SafetyHalt).
func (r *Rollback) Run(ctx context.Context) error {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		_, e := r.Check(ctx)
		switch {
		case e == nil, errors.Is(e, shardcap.ErrUnavailable), errors.Is(e, core.ErrConflict), errors.Is(e, ErrSafetyHalt):
		case errors.Is(e, ErrFinalityConflict):
			<-ctx.Done()
			return nil
		case ctx.Err() != nil:
			return nil
		default:
			return e
		}
	}
}
