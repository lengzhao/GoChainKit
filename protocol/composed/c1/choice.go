package c1

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/pluginkit"
)

const (
	version   = "c1/v1/21/15/24/240"
	termSlots = 240
)

type BaseChoice interface {
	composed.Choice
	composed.PlaceholderChoice
}

// References must prove coverage of the exact ID, not just a height.
type References = chain.ReferenceChecker
type ChoiceDeps struct {
	Base       BaseChoice         `json:"base"`
	Members    validator.Provider `json:"members"`
	Verifier   Verifier           `json:"verifier"`
	References References         `json:"references,omitempty"`
}

type Choice struct {
	BaseChoice
	deps ChoiceDeps
}

type ChoiceConfig struct{}

func init() { pluginkit.Register("protocol/composed/c1/choice", NewChoice) }

func NewChoice(_ ChoiceConfig, d ChoiceDeps) (*Choice, error) {
	if capability.IsNil(d.Base) || d.Base.ID() == "" || capability.IsNil(d.Members) || d.Members.Identity() == "" || capability.IsNil(d.Verifier) {
		return nil, errors.New("missing C1 choice dependency")
	}
	return &Choice{d.Base, d}, nil
}

func (c *Choice) ID() string {
	return fmt.Sprintf("%s/%x/%x", version, c.deps.Members.Identity(), c.BaseChoice.ID())
}

func (c *Choice) AllowsSideBranchPruning() bool {
	p, ok := c.BaseChoice.(chain.SideBranchPruning)
	return ok && p.AllowsSideBranchPruning()
}
func (c *Choice) CheckReference(ctx context.Context, r chain.BranchReference) error {
	if capability.IsNil(c.deps.References) {
		return chain.ErrDependency
	}
	return c.deps.References.CheckReference(ctx, r)
}

type slotRule interface {
	composed.SlotClock
	PlaceholderBlocks() bool
	MembershipID() core.ID
}
type verifier struct {
	References
	p        composed.DecisionProtocol
	rule     slotRule
	deps     ChoiceDeps
	platform [32]byte
	shard    uint64
	binding  core.ID
	dynamic  bool
	layout   *shard.Layout
}

func (c *Choice) BindDecisions(p composed.DecisionProtocol, r composed.Rule, l *shard.Layout, binding core.ID) (chain.DecisionVerifier, error) {
	rule, ok := r.(slotRule)
	if !ok || !rule.PlaceholderBlocks() || rule.MembershipID() != c.deps.Members.Identity() || l == nil || l.Delay != 60 {
		return nil, errors.New("C1 requires matching rotating membership, empty blocks and shard with K=60")
	}
	dynamic := l.Start(l.Shard) != 0
	if dynamic {
		startup, ok := r.(interface{ StartupPlaceholder(uint64) bool })
		_, hasReader := c.deps.References.(shard.FinalizedRosterReader)
		if !ok || !startup.StartupPlaceholder(handoffHeight) || startup.StartupPlaceholder(handoffHeight+1) || !hasReader || len(l.Authorization(l.Shard)) != 32 || len(l.ParentBlock(l.Shard)) != 32 || l.Start(l.Shard) < 60 || l.Start(l.Shard)-60 < l.Start(l.Shard>>1) {
			return nil, errors.New("missing C1 startup authorization")
		}
	}
	for d := range shard.Directions {
		id, ok := shard.Neighbor(l.Shard, d)
		if !ok {
			continue
		}
		if start, exists := l.Activation(id); exists && (start != 0 && len(l.Authorization(id)) != 32 || capability.IsNil(c.deps.References)) {
			return nil, fmt.Errorf("C1 requires authorized neighbor %d and finality verification", id)
		}
	}
	return &verifier{c, p, rule, c.deps, l.Platform, l.Shard, binding, dynamic, l}, nil
}

type authorityLedger interface {
	core.LedgerReader
	AncestorAt(context.Context, core.ID, uint64) (core.ID, error)
}

func (v *verifier) CommitteeAt(ctx context.Context, anchor core.Block) (*Committee, error) {
	// Resolve both rosters through one execution view. A header-only pin
	// or a provider's warm cache cannot authorize a C1 decision.
	l, ok := composed.History(ctx).(authorityLedger)
	if !ok || capability.IsNil(l) {
		return nil, errors.New("C1 authority requires ledger state and ancestor lookup")
	}
	a, err := composed.Unwrap(anchor)
	if err != nil {
		return nil, err
	}
	f := a.Header.Height
	h, valid := nextCheckpoint(f, v.dynamic)
	if !valid || core.ID(a.Header.Binding) != v.binding {
		return nil, errors.New("invalid C1 anchor")
	}

	set, err := v.deps.Members.Members(ctx, anchor)
	if err != nil {
		return nil, err
	}
	if v.dynamic && f < handoffHeight {
		check := func(ctx context.Context) error {
			parent := v.shard >> 1
			height := v.layout.Start(v.shard) - 60 - v.layout.Start(parent)
			source := v.deps.References.(shard.FinalizedRosterReader)
			id, roster, err := source.FinalizedRoster(ctx, parent, height)
			if err != nil {
				return err
			}
			if id != v.layout.ParentBlock(v.shard) || !bytes.Equal(roster, shard.AppendMembers(nil, set.Members)) {
				return core.ErrConflict
			}
			return nil
		}
		if scheduler, ok := chain.HeadCheckSchedulerFrom(ctx).(interface {
			DeferAuthorityCheck(context.Context, func(context.Context) error) error
		}); ok {
			// The ordered set at every other startup F is compared to genesis below.
			if f == 0 {
				if err := scheduler.DeferAuthorityCheck(ctx, check); err != nil {
					return nil, err
				}
			}
		} else if err := check(ctx); err != nil {
			return nil, err
		}
	}
	term := (f + 1) / termSlots
	first := uint64(0)
	if v.dynamic && term == 0 && f >= handoffHeight {
		first = handoffHeight
	} else if term > 0 {
		first = term*termSlots - 1
	}
	// A misaligned election schedule must not silently replace voters in
	// the middle of a term. Compare the actual ordered IDs and keys, not
	// anchor-specific metadata. Batch and KV supply the execution view.
	if f != first {
		id, err := l.AncestorAt(ctx, anchor.ID(), first)
		if err != nil {
			return nil, err
		}
		start, err := l.Block(ctx, id)
		if err != nil {
			return nil, err
		}
		initial, err := v.deps.Members.Members(ctx, start)
		if err != nil {
			return nil, err
		}
		if initial.Anchor != id || shard.SetID(initial.Members) != shard.SetID(set.Members) {
			return nil, errors.New("C1 committee changed within a term")
		}
	}
	return NewCommittee(Checkpoint{Version: checkpointVersion(f, v.dynamic), Platform: v.platform, Shard: v.shard, Chain: v.binding, Term: term, F: f, Anchor: anchor.ID(), H: h}, set, v.deps.Verifier)
}

// VerifyDecisionAt resolves authority from the same ledger being verified,
// even during cold start and offline snapshot verification.
func (v *verifier) VerifyDecisionAt(ctx context.Context, l core.LedgerReader, anchor core.Block, d chain.Decision) error {
	if capability.IsNil(l) {
		return errors.New("missing C1 decision ledger")
	}
	return v.VerifyDecision(composed.WithHistory(ctx, l), anchor, d)
}

func (v *verifier) VerifyDecision(ctx context.Context, anchor core.Block, d chain.Decision) error {
	c, err := v.CommitteeAt(ctx, anchor)
	if err != nil {
		return err
	}
	_, err = c.decisionProof(ctx, d)
	return err
}

func (c *Committee) decisionProof(ctx context.Context, d chain.Decision) (Proof, error) {
	if !c.point.matchesDecision(d, d.To.ID) {
		return nil, errors.New("unexpected C1 decision boundary")
	}
	var proof Proof
	if err := wirecodec.Unmarshal(d.Proof, &proof); err != nil {
		return nil, err
	}
	if err := c.VerifyProof(ctx, proof); err != nil {
		return nil, err
	}
	if proof[0].Phase != Precommit || proof[0].Value != d.To.ID {
		return nil, errors.New("wrong C1 decision proof")
	}
	return proof, nil
}

func (v *verifier) SlotEnd(h uint64) (int64, error) {
	if h == math.MaxUint64 {
		return 0, errors.New("C1 slot overflow")
	}
	return v.rule.Timestamp(h + 1)
}

func (v *verifier) VerifySegment(ctx context.Context, l core.LedgerReader, d chain.Decision) error {
	anchor, err := l.Block(ctx, d.From.ID)
	if err != nil {
		return err
	}
	c, err := v.CommitteeAt(composed.WithHistory(ctx, l), anchor)
	if err != nil {
		return err
	}
	if _, err = c.decisionProof(ctx, d); err != nil {
		return err
	}
	h := historyReader{v.p, l}
	body, err := h.collect(ctx, c.point, d.To.ID)
	if err != nil {
		return err
	}
	id, _, err := h.VerifyHistory(ctx, c.point, body)
	if err == nil && id != d.To.ID {
		return core.ErrConflict
	}
	return err
}

// Journal bodies contain full block bytes in ascending order. An ID supplied
// by a peer is never a substitute for locally executed, available blocks.
type historyReader struct {
	protocol composed.DecisionProtocol
	ledger   core.LedgerReader
}

func (h historyReader) collect(ctx context.Context, p Checkpoint, id core.ID) ([]byte, error) {
	blocks := make([][]byte, p.H-p.F)
	for i := len(blocks) - 1; i >= 0; i-- {
		b, err := h.ledger.Block(ctx, id)
		if err != nil {
			return nil, err
		}
		if blocks[i], err = h.protocol.EncodeBlock(b); err != nil {
			return nil, err
		}
		if id, err = h.protocol.Parent(b); err != nil {
			return nil, err
		}
	}
	if id != p.Anchor {
		return nil, core.ErrConflict
	}
	return wirecodec.Marshal(blocks)
}

func (h historyReader) VerifyHistory(ctx context.Context, p Checkpoint, body []byte) (core.ID, uint64, error) {
	var blocks [][]byte
	if err := wirecodec.Unmarshal(body, &blocks); err != nil {
		return "", 0, err
	}
	if uint64(len(blocks)) != p.H-p.F {
		return "", 0, errors.New("incomplete C1 history")
	}
	parent, err := h.ledger.Block(ctx, p.Anchor)
	if err != nil {
		return "", 0, err
	}
	var score uint64
	for i, raw := range blocks {
		b, err := h.protocol.DecodeBlock(raw)
		if err != nil {
			return "", 0, err
		}
		stored, err := h.ledger.Block(ctx, b.ID())
		if err != nil {
			return "", 0, err
		}
		data, err := h.protocol.EncodeBlock(stored)
		if err != nil {
			return "", 0, err
		}
		if !bytes.Equal(raw, data) {
			return "", 0, errors.New("C1 history differs from stored block")
		}
		snap, err := h.ledger.Snapshot(ctx, parent.ID())
		if err != nil {
			return "", 0, err
		}
		result, err := h.protocol.ExecuteWithHistory(ctx, h.ledger, snap, b)
		if err = errors.Join(err, snap.Close()); err != nil {
			return "", 0, err
		}
		if err = h.protocol.ValidateBlock(ctx, h.ledger, parent, b, result); err != nil {
			return "", 0, err
		}
		e, err := composed.Unwrap(b)
		if err != nil || e.Header.Height != p.F+uint64(i)+1 || core.ID(e.Header.Binding) != p.Chain || len(e.Header.Timeout) != 0 {
			return "", 0, errors.New("invalid C1 block position")
		}
		if !composed.IsPlaceholder(e) {
			if len(e.Proof) == 0 {
				return "", 0, errors.New("unsigned C1 producer")
			}
			score++
		}
		parent = b
	}
	return parent.ID(), score, nil
}

// ValidationRoster resolves the authority for a verified block, not its successor.
func (v *verifier) ValidationRoster(ctx context.Context, l core.LedgerReader, shardID, height uint64, id core.ID) ([]byte, error) {
	if v.shard != shardID {
		return nil, core.ErrConflict
	}
	b, err := l.Block(ctx, id)
	if err != nil {
		return nil, err
	}
	env, err := composed.Unwrap(b)
	if err != nil {
		return nil, err
	}
	if env.ID() != id || env.Header.Height != height || core.ID(env.Header.Binding) != v.binding {
		return nil, core.ErrConflict
	}
	predecessor := id
	if height != 0 {
		predecessor = core.ID(env.Header.Parent)
		b, err = l.Block(ctx, predecessor)
		if err != nil {
			return nil, err
		}
		prev, err := composed.Unwrap(b)
		if err != nil {
			return nil, err
		}
		if prev.ID() != predecessor || prev.Header.Height != height-1 || core.ID(prev.Header.Binding) != v.binding {
			return nil, core.ErrConflict
		}
	}
	set, err := v.deps.Members.Members(composed.WithHistory(ctx, l), b)
	if err != nil {
		return nil, err
	}
	if set.Anchor != predecessor || len(set.Members) != Members || shard.CheckCommittee(set.Members) != nil {
		return nil, core.ErrConflict
	}
	return shard.AppendMembers(nil, set.Members), nil
}

func (c *Choice) NewConfirmationReader(store core.ChainStore) (shard.ConfirmationReader, error) {
	l, ok := store.(interface {
		authorityLedger
		Finality(context.Context) (chain.Decision, bool, error)
	})
	if !ok {
		return nil, errors.New("C1 requires installed finality and ancestry")
	}
	return func(ctx context.Context, _ core.ID) (uint64, core.ID, error) {
		d, pending, err := l.Finality(ctx)
		if err != nil {
			return 0, "", err
		}
		if pending {
			return 0, "", chain.ErrDependency
		}
		if d.To.ID == "" || d.To.Height > 0 && len(d.Proof) == 0 {
			return 0, "", core.ErrConflict
		}
		return d.To.Height, d.To.ID, nil
	}, nil
}

func (c *Choice) FinalizedRoster(ctx context.Context, id, height uint64) (core.ID, []byte, error) {
	reader, ok := c.deps.References.(shard.FinalizedRosterReader)
	if !ok {
		return "", nil, errors.New("C1 requires installed roster reader")
	}
	return reader.FinalizedRoster(ctx, id, height)
}

// RetainValidationStates keeps historical parent authorization reproducible
// on full nodes where the hub serves dynamic roster requests.
func (v *verifier) RetainValidationStates() bool {
	_, ok := v.deps.References.(shard.FinalizedRosterReader)
	return ok
}

func (c *Choice) SupportsDynamicReferences() bool {
	r, ok := c.deps.References.(shard.FinalizedRosterReader)
	return ok && !capability.IsNil(r)
}
