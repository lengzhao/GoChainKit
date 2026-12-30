package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

const decisionNS = "decisions"

var cursorKey = []byte("finalityCursor")

// Keep the two heads until the importer has reconciled the pool. The blocks
// already contain the entire delta, including transaction order.
type publication struct {
	Decision chaincap.Decision
	Old, New core.ID
}

func readPublication(tx capstorage.Reader) (publication, error) {
	var f chaincap.Point
	if err := get(tx, "meta", cursorKey, &f); err != nil {
		return publication{}, err
	}
	if f.Height == 0 {
		return publication{Decision: chaincap.Decision{To: f}}, nil
	}
	var p publication
	if err := get(tx, decisionNS, heightKey(f.Height), &p); err != nil {
		return p, err
	}
	if p.Decision.To != f || (p.Old == "") != (p.New == "") {
		return p, core.ErrConflict
	}
	if p.Old != "" {
		var head core.ID
		if err := get(tx, "meta", []byte("head"), &head); err != nil {
			return p, err
		}
		if p.New != head || p.New == p.Old {
			return p, fmt.Errorf("pending pool delta does not match canonical head: %w", core.ErrConflict)
		}
	}
	return p, nil
}

// No canonical change may invalidate the delta between publication and ack.
// Check in the switch transaction too, even after a linked preflight.
func (s *KVStore) checkSwitch(tx capstorage.Reader) error {
	if s.finality == nil {
		return nil
	}
	p, err := readPublication(tx)
	if err != nil {
		return err
	}
	if p.Old != "" {
		return fmt.Errorf("pending decision pool reconciliation: %w", core.ErrConflict)
	}
	return nil
}

// Finality returns the installed certificate, or genesis with no proof.
// Pending means the pool delta still needs acknowledgement.
func (s *KVStore) Finality(ctx context.Context) (d chaincap.Decision, pending bool, err error) {
	if s.finality == nil {
		return d, false, fmt.Errorf("no external finality")
	}
	err = s.canonicalView(ctx, func(tx capstorage.Reader) error {
		p, e := readPublication(tx)
		d, pending = p.Decision, p.Old != ""
		return e
	})
	return
}

// DecisionAt reads an installed checkpoint from the durable proof chain.
// Never expose a record beyond the published cursor.
func (s *KVStore) DecisionAt(ctx context.Context, height uint64) (chaincap.Decision, error) {
	var p publication
	if s.finality == nil || height == 0 {
		return p.Decision, core.ErrNotFound
	}
	err := s.canonicalView(ctx, func(tx capstorage.Reader) error {
		current, err := readPublication(tx)
		if err != nil {
			return err
		}
		if height > current.Decision.To.Height {
			return core.ErrNotFound
		}
		if err := get(tx, decisionNS, heightKey(height), &p); err != nil {
			return err
		}
		if p.Decision.To.Height != height || p.Decision.From.Height >= height {
			return core.ErrConflict
		}
		return nil
	})
	return p.Decision, err
}

// An opening ledger verifies against its private database reader. A provider
// bound to the public handle cannot read it until Start completes.
type decisionViewVerifier interface {
	VerifyDecisionAt(context.Context, core.LedgerReader, core.Block, chaincap.Decision) error
	VerifySegment(context.Context, core.LedgerReader, chaincap.Decision) error
}

// Protect the immediately preceding anchor too: recovery of the most recent
// signing journal replays every candidate from that state, including losers.
func protectFinality(tx capstorage.Reader, graph map[core.ID]branchNode, head core.ID) error {
	p, err := readPublication(tx)
	if err != nil {
		return err
	}
	n := graph[head]
	n.Finalized = p.Decision.From.ID
	graph[head] = n
	return nil
}

func (s *KVStore) verifyDecisions(ctx context.Context, x branchIndex) error {
	var records []publication
	var f chaincap.Point
	err := s.view(ctx, func(tx capstorage.Reader) error {
		if err := get(tx, "meta", cursorKey, &f); err != nil {
			return err
		}
		return tx.Scan(decisionNS, nil, func(k, raw []byte) error {
			var p publication
			if err := decodeGob(raw, &p); err != nil {
				return err
			}
			if !bytes.Equal(k, heightKey(p.Decision.To.Height)) {
				return core.ErrConflict
			}
			records = append(records, p)
			return nil
		})
	})
	if err != nil {
		return err
	}
	last := chaincap.Point{ID: x.path[0]}
	for _, p := range records {
		d := p.Decision
		if d.From != last || d.To.Height <= last.Height || d.To.Height >= uint64(len(x.path)) || x.path[d.To.Height] != d.To.ID {
			return fmt.Errorf("broken finality chain")
		}
		if p.Old != "" || p.New != "" {
			v := s.storedView(ctx)
			oldOK, err := v.isAncestor(d.From.ID, p.Old)
			if err != nil {
				return err
			}
			newOK, err := v.isAncestor(d.To.ID, p.New)
			if err != nil {
				return err
			}
			if d.To != f || p.New != x.head || !oldOK || !newOK || p.Old == p.New {
				return fmt.Errorf("invalid pending pool delta")
			}
		}
		anchor, err := s.Block(ctx, last.ID)
		if err != nil {
			return err
		}
		if err = s.finality.VerifyDecisionAt(ctx, s, anchor, d); err != nil {
			return err
		}
		last = d.To
	}
	if last != f {
		return fmt.Errorf("finality cursor mismatch")
	}
	return s.verifyState(ctx, f.ID)
}

// CandidatesAt includes noncanonical, executed blocks. It is a local lookup,
// not a source of trusted scores or evidence of ancestry.
func (s *KVStore) CandidatesAt(ctx context.Context, height uint64) ([]core.ID, error) {
	if s.finality == nil {
		return nil, fmt.Errorf("no external finality")
	}
	// Reuse the bounded side index. Avoid scanning every canonical block before
	// each vote. Coordinate with linked rewinds and pruning as for admission.
	if s.group != nil {
		done, err := s.group.BeginWrite()
		if err != nil {
			return nil, err
		}
		defer done()
	}
	s.pruneMu.RLock()
	defer s.pruneMu.RUnlock()
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	sides, err := s.sideState(ctx)
	if err != nil {
		return nil, err
	}
	var out []core.ID
	err = s.view(ctx, func(tx capstorage.Reader) error {
		id, err := getCanonical(tx, height)
		if err == nil {
			out = append(out, id)
		} else if err != core.ErrNotFound {
			return err
		}
		for id := range sides.parents {
			if err := ctx.Err(); err != nil {
				return err
			}
			l, err := getLink(tx, id)
			if err != nil {
				return err
			}
			if l.Height == height {
				out = append(out, id)
			}
		}
		return nil
	})
	slices.Sort(out)
	return out, err
}

// Only the decided prefix overrides preference. Preserve E when compatible,
// otherwise select the best stored descendant so startup sees the same winner.
func (s *KVStore) decidedHead(ctx context.Context, v *branchView, head, target core.ID) (core.ID, error) {
	if ok, err := v.isAncestor(target, head); err != nil || ok {
		return head, err
	}
	if ok, err := keepsFinality(v, head, target); err != nil {
		return "", err
	} else if !ok {
		return "", core.ErrConflict
	}
	sides, err := s.scanSides(ctx)
	if err != nil {
		return "", err
	}
	best := target
	for _, id := range slices.Sorted(maps.Keys(sides)) {
		if ok, err := v.isAncestor(target, id); err != nil {
			return "", err
		} else if !ok || id == target {
			continue
		}
		plan, err := planBranch(ctx, s.p.(chaincap.BranchProtocol), s.policy, s, v, best, id, s.body)
		if err != nil {
			return "", err
		}
		best = plan.Head
	}
	return best, nil
}

func (s *KVStore) PublishDecision(ctx context.Context, d chaincap.Decision) (chaincap.BranchChange, error) {
	var change chaincap.BranchChange
	if s.finality == nil {
		return change, fmt.Errorf("no external finality")
	}
	d.Proof = bytes.Clone(d.Proof)
	if s.group != nil {
		done, err := s.group.BeginWrite()
		if err != nil {
			return change, err
		}
		defer done()
	}
	s.pruneMu.RLock()
	defer s.pruneMu.RUnlock()
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	var current publication
	if err := s.view(ctx, func(tx capstorage.Reader) error {
		p, e := readPublication(tx)
		current = p
		return e
	}); err != nil {
		return change, err
	}
	v := s.storedView(ctx)
	protocol := s.p.(chaincap.BranchProtocol)
	head, err := s.Head(ctx)
	if err != nil {
		return change, err
	}
	f := current.Decision.To
	if d.To.Height <= d.From.Height || d.From != f && d.To != f {
		return change, core.ErrConflict
	}
	anchor, err := s.Block(ctx, d.From.ID)
	if err != nil {
		return change, err
	}
	if err = s.finality.VerifyDecisionAt(ctx, s, anchor, d); err != nil {
		return change, err
	}
	if d.To == f {
		if d.From != current.Decision.From {
			return change, core.ErrConflict
		}
		if current.Old == "" {
			return chaincap.BranchChange{OldHead: head, NewHead: head}, nil
		}
		plan, err := reorgPlan(v, current.Old, current.New)
		if err != nil {
			return change, err
		}
		return branchChange(ctx, protocol, v, current.Old, plan, s.body)
	}
	if current.Old != "" {
		return change, fmt.Errorf("pending decision pool reconciliation")
	}
	l, err := v.link(d.To.ID)
	if err != nil {
		return change, err
	}
	if l.Height != d.To.Height {
		return change, core.ErrConflict
	}
	if ok, err := v.isAncestor(f.ID, d.To.ID); err != nil {
		return change, err
	} else if !ok {
		return change, core.ErrConflict
	}
	if err = s.finality.VerifySegment(ctx, s, d); err != nil {
		return change, err
	}
	next, err := s.decidedHead(ctx, v, head, d.To.ID)
	if err != nil {
		return change, err
	}
	if err = s.verifyState(ctx, d.To.ID); err != nil {
		return change, err
	}
	if next != d.To.ID && next != head {
		if err = s.verifyState(ctx, next); err != nil {
			return change, err
		}
	}
	plan, err := reorgPlan(v, head, next)
	if err != nil {
		return change, err
	}
	change, err = branchChange(ctx, protocol, v, head, plan, s.body)
	if err != nil {
		return change, err
	}
	record := publication{Decision: d}
	if next != head {
		record.Old, record.New = head, next
	}
	write := func(rewinds []chaincap.Rewind) error {
		return s.update(ctx, func(tx capstorage.Writer) error {
			actual, e := readPublication(tx)
			if e != nil {
				return e
			}
			if actual.Decision.To != f || actual.Old != "" {
				return core.ErrConflict
			}
			if e = writeSwitch(tx, head, plan, rewinds); e != nil {
				return e
			}
			if e = put(tx, decisionNS, heightKey(d.To.Height), record); e != nil {
				return e
			}
			return put(tx, "meta", cursorKey, d.To)
		})
	}
	if s.group != nil && next != head {
		err = s.group.Publish(ctx, s.linked.BranchShard(), change, write)
	} else {
		err = write(nil)
	}
	// A lost acknowledgement may also have advanced F. A retry can
	// always re-derive admission from the journal.
	if err == nil || errors.Is(err, capstorage.ErrCommitUnknown) || errors.Is(err, core.ErrCommitUnknown) {
		s.recovery = nil
	}
	s.sidesDirty.Store(true)
	if errors.Is(err, capstorage.ErrCommitUnknown) {
		err = errors.Join(core.ErrCommitUnknown, err)
	}
	return change, err
}

func (s *KVStore) AcknowledgeDecision(ctx context.Context, f chaincap.Point) error {
	if s.finality == nil || f.Height == 0 {
		return core.ErrConflict
	}
	return s.update(ctx, func(tx capstorage.Writer) error {
		p, err := readPublication(tx)
		if err != nil {
			return err
		}
		if p.Decision.To != f {
			return core.ErrConflict
		}
		if p.Old == "" {
			return nil
		}
		p.Old, p.New = "", ""
		return put(tx, decisionNS, heightKey(f.Height), p)
	})
}

// PrepareDecision grants a local admission exception only for exact IDs
// committed by a verified certificate. The optional ascending suffix proves
// the path back to a stored ancestor. It grants no execution or publication
// privileges. Import still validates every block, including its seal.
func (s *KVStore) PrepareDecision(ctx context.Context, d chaincap.Decision, suffix []core.Block) error {
	if s.finality == nil || d.To.Height <= d.From.Height || uint64(len(suffix)) > d.To.Height-d.From.Height {
		return core.ErrConflict
	}
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	current, pending, err := s.Finality(ctx)
	if err != nil {
		return err
	}
	if pending || current.To != d.From {
		return core.ErrConflict
	}
	anchor, err := s.Block(ctx, d.From.ID)
	if err != nil {
		return err
	}
	if err = s.finality.VerifyDecisionAt(ctx, s, anchor, d); err != nil {
		return err
	}
	if len(s.recovery) != 0 && s.recovery[d.To.ID] != d.To.Height {
		return core.ErrConflict
	}
	path := map[core.ID]uint64{d.To.ID: d.To.Height}
	id, height := d.To.ID, d.To.Height
	protocol := s.p.(chaincap.BranchProtocol)
	for i := len(suffix) - 1; i >= 0; i-- {
		b := suffix[i]
		if b == nil || b.ID() != id {
			return core.ErrConflict
		}
		id, err = protocol.Parent(b)
		if err != nil {
			return err
		}
		height--
		if i > 0 {
			path[id] = height
		}
	}
	if len(suffix) > 0 {
		if err = s.checkRecoveryParent(ctx, id, height, d.From); err != nil {
			return err
		}
	}
	if len(path) > len(s.recovery) {
		s.recovery = path
	}
	return nil
}

func (s *KVStore) checkRecoveryParent(ctx context.Context, parent core.ID, height uint64, f chaincap.Point) error {
	v := s.storedView(ctx)
	l, err := v.link(parent)
	if err != nil {
		return err
	}
	if l.Height != height {
		return core.ErrConflict
	}
	a, err := v.ancestorAt(parent, f.Height)
	if err != nil {
		return err
	}
	if a != f.ID {
		return core.ErrConflict
	}
	return nil
}

// Called under sideMu at both admission and commit. Capacity and depth
// restrictions remain unchanged for every other block.
func (s *KVStore) recoveryBlock(ctx context.Context, parent, id core.ID) (bool, error) {
	height, ok := s.recovery[id]
	if !ok {
		return false, nil
	}
	current, pending, err := s.Finality(ctx)
	if err != nil {
		return false, err
	}
	if pending || height <= current.To.Height {
		return false, core.ErrConflict
	}
	return true, s.checkRecoveryParent(ctx, parent, height-1, current.To)
}

// CanonicalFinality reads the requested canonical block and the installed
// decision in one view. An empty checkpoint means no external finality.
// Pending pool reconciliation does not revoke an installed decision.
func (s *KVStore) CanonicalFinality(ctx context.Context, height uint64) (block, checkpoint chaincap.Point, err error) {
	err = s.canonicalView(ctx, func(tx capstorage.Reader) error {
		id, e := getCanonical(tx, height)
		if e != nil {
			return e
		}
		block = chaincap.Point{Height: height, ID: id}
		if s.finality == nil {
			return nil
		}
		p, e := readPublication(tx)
		if e != nil {
			return e
		}
		f := p.Decision.To
		if f.Height > 0 && len(p.Decision.Proof) == 0 {
			return core.ErrConflict
		}
		canonical, e := getCanonical(tx, f.Height)
		if e != nil {
			return e
		}
		if canonical != f.ID || f.ID == "" {
			return core.ErrConflict
		}
		checkpoint = f
		return nil
	})
	return
}
