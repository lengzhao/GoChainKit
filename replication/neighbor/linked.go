package neighbor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	storagecap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

// One writer per full node. Only a multi-ledger switch excludes canonical
// reads. The gate covers the durable switch and restart reconciliation.
type branchGroup struct {
	writer    sync.Mutex
	gate      sync.RWMutex
	halted    atomic.Bool
	ledgers   map[uint64]chaincap.LinkedLedger
	startup   *joinRound
	preferred map[uint64][]core.ID          // displaced candidates, rebuilt on restart
	anchors   map[uint64]map[uint64]core.ID // child genesis dependencies
}
type joinRound struct {
	checks   map[uint64]func(context.Context) error
	expected []uint64
	done     chan struct{}
	err      error
}
type recovering struct{}
type recoveryChecks struct {
	authority func(context.Context) error
	preferred []core.ID
	head      func(context.Context) error
}
type publishing struct{}

func (h *Hub) RecoveryContext(ctx context.Context) context.Context {
	return context.WithValue(chaincap.WithHeadCheckScheduler(ctx, h), recovering{}, new(recoveryChecks))
}

// DeferHeadCheck schedules local validation after all certificate chains
// have been verified, before any linked change or successful Join.
func (h *Hub) DeferHeadCheck(ctx context.Context, check func(context.Context) error) error {
	checks, _ := ctx.Value(recovering{}).(*recoveryChecks)
	if checks == nil || checks.head != nil || check == nil {
		return core.ErrConflict
	}
	checks.head = check
	return nil
}

// CheckPreferredSide rejects a preferred side unless its dependencies
// exclude it. During parallel ledger recovery defer until all heads exist.
func (h *Hub) CheckPreferredSide(ctx context.Context, id uint64, b core.Block) error {
	if checks, _ := ctx.Value(recovering{}).(*recoveryChecks); checks != nil {
		checks.preferred = append(checks.preferred, b.ID())
		return nil
	}
	ok, err := h.compatible(ctx, h.ledgers[id], b, nil)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("shard %d canonical branch violates policy", id)
	}
	return nil
}
func (h *Hub) BeginRead(ctx context.Context) (func(), error) {
	if ctx.Value(publishing{}) == h {
		return func() {}, nil
	}
	h.gate.RLock()
	if h.halted.Load() {
		h.gate.RUnlock()
		return nil, core.ErrCommitUnknown
	}
	return h.gate.RUnlock, nil
}
func (h *Hub) BeginWrite() (func(), error) {
	h.writer.Lock()
	if h.halted.Load() {
		h.writer.Unlock()
		return nil, core.ErrCommitUnknown
	}
	return h.writer.Unlock, nil
}

// ExpectShards adds checkpoint children before the root ledger opens.
// The returned callback unblocks all waiters if a child cannot even open
// its ledger. It has no effect once this startup round has completed.
func (h *Hub) ExpectShards(ids []uint64) func(error) {
	h.writer.Lock()
	defer h.writer.Unlock()
	if h.startup == nil {
		h.startup = &joinRound{done: make(chan struct{})}
	}
	round := h.startup
	round.expected = slices.Clone(ids)
	return func(err error) {
		h.writer.Lock()
		defer h.writer.Unlock()
		if err != nil && h.startup == round && round.err == nil {
			round.err = err
			close(round.done)
		}
	}
}

// All static shard servers register during assembly. Their ledgers open in
// parallel; no worker starts until the last ledger has reconciled the heads.
func (h *Hub) Join(ctx context.Context, l chaincap.LinkedLedger) (func(), error) {
	h.writer.Lock()
	id := l.BranchShard()
	if h.ledgers[id] != nil || h.halted.Load() {
		h.writer.Unlock()
		return nil, fmt.Errorf("cannot join shard %d", id)
	}
	if err := h.bindGenesis(ctx, l); err != nil {
		h.writer.Unlock()
		return nil, err
	}
	// Writers hold both locks. Reference checks also run during publication,
	// under writer, so they take only mu and release it before ledger I/O.
	h.mu.Lock()
	if h.ledgers == nil {
		h.ledgers = map[uint64]chaincap.LinkedLedger{}
	}
	h.ledgers[id] = l
	count := len(h.shards)
	h.mu.Unlock()
	checks, _ := ctx.Value(recovering{}).(*recoveryChecks)
	if checks != nil && len(checks.preferred) > 0 {
		if h.preferred == nil {
			h.preferred = make(map[uint64][]core.ID)
		}
		h.preferred[id] = checks.preferred
	}
	ctx = context.WithValue(ctx, recovering{}, nil)
	if h.startup == nil {
		h.startup = &joinRound{done: make(chan struct{})}
	}
	round := h.startup
	if checks != nil && (checks.head != nil || checks.authority != nil) {
		if round.checks == nil {
			round.checks = make(map[uint64]func(context.Context) error)
		}
		round.checks[id] = func(ctx context.Context) error {
			if checks.authority != nil {
				if err := checks.authority(ctx); err != nil {
					return err
				}
			}
			if checks.head != nil {
				return checks.head(ctx)
			}
			return nil
		}
	}
	leave := sync.OnceFunc(func() {
		h.writer.Lock()
		h.mu.Lock()
		delete(h.ledgers, id)
		h.mu.Unlock()
		delete(h.preferred, id)
		delete(round.checks, id)
		h.writer.Unlock()
	})
	if round.err == nil && len(h.ledgers) >= count && !slices.ContainsFunc(round.expected, func(id uint64) bool { return h.ledgers[id] == nil }) {
		h.gate.Lock()
		ctx = context.WithValue(ctx, publishing{}, h)
		for _, id := range slices.Sorted(maps.Keys(round.checks)) {
			if err := round.checks[id](ctx); err != nil {
				round.err = fmt.Errorf("shard %d recovered head: %w", id, err)
				break
			}
		}
		round.checks = nil
		if round.err == nil {
			round.err = h.recoverLinked(ctx)
		}
		h.gate.Unlock()
		h.startup = nil
		close(round.done)
	}
	h.writer.Unlock()
	select {
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	case <-round.done:
		if round.err != nil {
			leave()
			return nil, round.err
		}
		return leave, nil
	}
}

func (h *Hub) recoverLinked(ctx context.Context) error {
	for _, id := range slices.Sorted(maps.Keys(h.ledgers)) {
		l := h.ledgers[id]
		plan, err := l.PendingRewinds(ctx)
		if err != nil {
			return err
		}
		if len(plan) > 0 {
			for _, r := range plan {
				l := h.ledgers[r.Shard]
				if l == nil || r.Shard == id {
					return fmt.Errorf("unexpected rewind shard %d", r.Shard)
				}
				if err := l.CheckRewind(ctx, r); err != nil {
					return err
				}
			}
			if err = h.finish(ctx, l, plan); err != nil {
				return err
			}
		}
	}
	// Also repair a pre-upgrade mismatch. Each commit only shortens a
	// verified prefix, so repeating this scan after an interruption is safe.
	plan, err := h.plan(ctx, 0, nil)
	if err != nil {
		return err
	}
	if err = h.rewind(ctx, plan); err != nil {
		return err
	}
	return h.reselect(ctx)
}

func (h *Hub) rewind(ctx context.Context, plan []chaincap.Rewind) error {
	for _, r := range plan {
		l := h.ledgers[r.Shard]
		if err := l.Rewind(ctx, r); err != nil {
			return err
		}
		// Previously weaker siblings can also outrank the shortened prefix.
		ids, err := l.SideIDs(ctx)
		if err != nil {
			return err
		}
		if h.preferred == nil {
			h.preferred = make(map[uint64][]core.ID)
		}
		h.preferred[r.Shard] = ids
	}
	return nil
}
func (h *Hub) finish(ctx context.Context, source chaincap.LinkedLedger, plan []chaincap.Rewind) error {
	if err := h.rewind(ctx, plan); err != nil {
		return err
	}
	return source.ClearRewinds(ctx)
}

// Retry only candidates that still beat the current head but lack a
// dependency. A restored head can make another shard eligible in turn.
func (h *Hub) reselect(ctx context.Context) error {
	for changed := true; changed && len(h.preferred) > 0; {
		changed = false
		for _, id := range slices.Sorted(maps.Keys(h.preferred)) {
			candidates := h.preferred[id]
			delete(h.preferred, id)
			for _, candidate := range candidates {
				err := h.ledgers[id].Reconsider(ctx, candidate, func(c chaincap.BranchChange, write func([]chaincap.Rewind) error) error {
					if err := h.switchBranch(ctx, id, c, write); err != nil {
						return err
					}
					changed = true
					return nil
				})
				if onlyDependency(err) {
					h.preferred[id] = append(h.preferred[id], candidate)
					continue
				}
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (h *Hub) Publish(ctx context.Context, id uint64, c chaincap.BranchChange, write func([]chaincap.Rewind) error) error {
	if len(c.Detached) == 0 && len(h.preferred) == 0 {
		return h.switchBranch(ctx, id, c, write)
	}
	h.gate.Lock()
	defer h.gate.Unlock()
	ctx = context.WithValue(ctx, publishing{}, h)
	if err := h.switchBranch(ctx, id, c, write); err != nil {
		return err
	}
	if err := h.reselect(context.WithoutCancel(ctx)); err != nil {
		h.halted.Store(true)
		return errors.Join(core.ErrCommitUnknown, err)
	}
	return nil
}

func (h *Hub) switchBranch(ctx context.Context, id uint64, c chaincap.BranchChange, write func([]chaincap.Rewind) error) error {
	l := h.ledgers[id]
	if l == nil {
		return core.ErrClosed
	}
	if err := h.checkAnchors(ctx, l, c.OldHead, len(c.Detached), c.Attached); err != nil {
		return err
	}
	var plan []chaincap.Rewind
	var err error
	if len(c.Detached) > 0 {
		plan, err = h.plan(ctx, id, c.Detached)
		if err != nil {
			return err
		}
	}
	// A stored side branch may have been valid before a neighbor switched.
	// Recheck the entire promoted segment, even if its tip is a fresh block.
	targets := map[uint64]core.ID{}
	for _, r := range plan {
		targets[r.Shard] = r.Target
	}
	for _, b := range c.Attached {
		ok, err := h.compatible(ctx, l, b, targets)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotCanonical
		}
	}
	if len(plan) == 0 {
		return write(nil)
	}
	if err = write(plan); err != nil {
		if errors.Is(err, core.ErrCommitUnknown) || errors.Is(err, storagecap.ErrCommitUnknown) {
			h.halted.Store(true)
		}
		return err
	}
	if err = h.finish(context.WithoutCancel(ctx), l, plan); err != nil {
		h.halted.Store(true)
		return errors.Join(core.ErrCommitUnknown, err)
	}
	return nil
}

// Reference continuity makes a tip check sufficient for the retained
// prefix. Project the source onto the common ancestor, then strip invalid
// tips until no further dependency is lost. No reverse index is needed.
func (h *Hub) plan(ctx context.Context, source uint64, detached []core.Block) ([]chaincap.Rewind, error) {
	ids := slices.Sorted(maps.Keys(h.ledgers))
	heads := map[uint64]core.ID{}
	for _, id := range ids {
		head, err := h.ledgers[id].Head(ctx)
		if err != nil {
			return nil, err
		}
		heads[id] = head
	}
	targets := maps.Clone(heads)
	if source != 0 {
		l := h.ledgers[source]
		first, err := l.LedgerHeight(ctx, detached[len(detached)-1].ID())
		if err != nil {
			return nil, err
		}
		if first == 0 {
			return nil, core.ErrConflict
		}
		targets[source], err = l.AncestorAt(ctx, heads[source], first-1)
		if err != nil {
			return nil, err
		}
	}
	for changed := true; changed; {
		changed = false
		for _, id := range ids {
			if id == source {
				continue
			}
			l := h.ledgers[id]
			for {
				tip := targets[id]
				b, err := l.Block(ctx, tip)
				if err != nil {
					return nil, err
				}
				ok, err := h.compatible(ctx, l, b, targets)
				// A newly provisioned genesis may precede its parent ledger.
				// It cannot extend until the anchored history is available. A
				// known conflicting anchor is never allowed through this path.
				if source == 0 && err == ErrUnavailable && tip == heads[id] {
					height, e := l.LedgerHeight(ctx, tip)
					if e != nil {
						return nil, e
					}
					if height == 0 {
						break
					}
				}
				if err != nil {
					return nil, err
				}
				if ok {
					break
				}
				height, err := l.LedgerHeight(ctx, tip)
				if err != nil {
					return nil, err
				}
				if height == 0 {
					return nil, fmt.Errorf("shard %d genesis anchor conflict: %w", id, chaincap.ErrDependency)
				}
				targets[id], err = l.AncestorAt(ctx, tip, height-1)
				if err != nil {
					return nil, err
				}
				changed = true
			}
		}
	}
	var plan []chaincap.Rewind
	for _, id := range ids {
		if id == source || targets[id] == heads[id] {
			continue
		}
		r := chaincap.Rewind{Shard: id, Old: heads[id], Target: targets[id]}
		if err := h.ledgers[id].CheckRewind(ctx, r); err != nil {
			return nil, err
		}
		plan = append(plan, r)
	}
	return plan, nil
}

func onlyDependency(err error) bool {
	return replication.OnlyExpected(err, func(e error) bool { return e == chaincap.ErrDependency })
}

func (h *Hub) compatible(ctx context.Context, l chaincap.LinkedLedger, b core.Block, targets map[uint64]core.ID) (bool, error) {
	refs, err := l.BranchReferences(b)
	if err != nil {
		return false, err
	}
	// As in protocol validation, a missing proof must not mask a conflict
	// or local fault on another edge. Check all proofs before projection.
	if checker, ok := l.(chaincap.ReferenceChecker); ok {
		var waiting error
		for _, ref := range refs {
			if err := checker.CheckReference(ctx, ref); err != nil {
				if !onlyDependency(err) {
					return false, err
				}
				waiting = err
			}
		}
		if waiting != nil {
			return false, waiting
		}
	}
	for _, ref := range refs {
		peer := h.ledgers[ref.Shard]
		if peer == nil {
			return false, ErrUnavailable
		}
		head := targets[ref.Shard]
		if head == "" {
			head, err = peer.Head(ctx)
			if err != nil {
				return false, localFailure(err)
			}
		}
		top, err := peer.LedgerHeight(ctx, head)
		if err != nil {
			return false, localFailure(err)
		}
		if ref.Height > top {
			// Missing local history alone is never evidence for a rollback.
			height, e := peer.LedgerHeight(ctx, ref.ID)
			if replication.OnlyMissing(e) {
				return false, ErrUnavailable
			}
			if e != nil {
				return false, localFailure(e)
			}
			if height != ref.Height {
				return false, core.ErrConflict
			}
			return false, nil
		}
		got, err := peer.AncestorAt(ctx, head, ref.Height)
		if err != nil {
			return false, localFailure(err)
		}
		if got != ref.ID {
			return false, nil
		}
	}
	return true, nil
}

// BeginSeal keeps a draft built before a reorg from consuming a signing slot.
// Hold the writer lock only for the short local seal, never during execution.
func (h *Hub) BeginSeal(ctx context.Context, owner *core.LedgerIdentity, parent core.ID, b core.Block) (func(), error) {
	release, err := h.BeginWrite()
	if err != nil {
		return nil, err
	}
	for _, l := range h.ledgers {
		if l.LedgerID() != owner {
			continue
		}
		head, err := l.Head(ctx)
		if err == nil && head != parent {
			err = core.ErrConflict
		}
		if err == nil {
			err = h.checkAnchors(ctx, l, parent, 0, []core.Block{b})
		}
		if err == nil {
			var ok bool
			ok, err = h.compatible(ctx, l, b, nil)
			if err == nil && !ok {
				err = ErrNotCanonical
			}
		}
		if err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
	release()
	return nil, core.ErrLedgerMismatch
}

// A child can open before the parent has synchronized the anchor height.
// Remember that constraint even if the child temporarily goes offline.
func (h *Hub) bindGenesis(ctx context.Context, l chaincap.LinkedLedger) error {
	head, err := l.Head(ctx)
	if err != nil {
		return err
	}
	id, err := l.AncestorAt(ctx, head, 0)
	if err != nil {
		return err
	}
	genesis, err := l.Block(ctx, id)
	if err != nil {
		return err
	}
	refs, err := l.BranchReferences(genesis)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if h.anchors == nil {
			h.anchors = make(map[uint64]map[uint64]core.ID)
		}
		if h.anchors[ref.Shard] == nil {
			h.anchors[ref.Shard] = make(map[uint64]core.ID)
		}
		anchors := h.anchors[ref.Shard]
		if old, ok := anchors[ref.Height]; ok && old != ref.ID {
			return fmt.Errorf("shard %d changed genesis anchor: %w", l.BranchShard(), core.ErrConflict)
		}
		anchors[ref.Height] = ref.ID
	}
	return nil
}

func (h *Hub) checkAnchors(ctx context.Context, l chaincap.LinkedLedger, old core.ID, removed int, attached []core.Block) error {
	anchors := h.anchors[l.BranchShard()]
	if len(anchors) == 0 {
		return nil
	}
	height, err := l.LedgerHeight(ctx, old)
	if err != nil {
		return err
	}
	if uint64(removed) > height {
		return core.ErrConflict
	}
	fork := height - uint64(removed)
	for at, want := range anchors {
		if at <= fork {
			continue
		}
		offset := at - fork
		if offset > uint64(len(attached)) {
			if at > height {
				continue
			} // neither branch has reached the anchor
		} else if attached[offset-1].ID() == want {
			continue
		}
		return fmt.Errorf("shard %d conflicts with child genesis at height %d: %w", l.BranchShard(), at, chaincap.ErrDependency)
	}
	return nil
}

// DeferAuthorityCheck runs after all local proof chains have been verified
// and before any ledger can leave the recovery barrier.
func (h *Hub) DeferAuthorityCheck(ctx context.Context, check func(context.Context) error) error {
	checks, _ := ctx.Value(recovering{}).(*recoveryChecks)
	if checks == nil || checks.authority != nil || check == nil {
		return core.ErrConflict
	}
	checks.authority = check
	return nil
}
