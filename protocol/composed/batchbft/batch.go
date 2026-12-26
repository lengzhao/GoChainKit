package batchbft

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

type BatchProtocol interface {
	composed.DecisionProtocol
	DecisionVerifier() chain.DecisionVerifier
}
type BatchLedger interface {
	authorityLedger
	CandidatesAt(context.Context, uint64) ([]core.ID, error)
	Finality(context.Context) (chain.Decision, bool, error)
}

type Installer interface {
	core.ProtocolBound
	core.LedgerBound
	InstallDecision(context.Context, chain.Decision) error
}

type BatchDeps struct {
	Protocol BatchProtocol
	Ledger   BatchLedger
	Importer Installer
	Signer   signer.Signer
	Observer bool // explicit non-signing catch-up, with a separate journal
	DB       storage.Database
	Clock    func() time.Time
	Skew     time.Duration
}

// Batch owns the sole active journal for one member and one checkpoint.
// Its host supplies timers and delivers verified/imported blocks before voting.
type Batch struct {
	mu      sync.Mutex
	deps    BatchDeps
	rules   BatchRules
	journal *Journal
	history historyReader
	start   time.Time
}

// BatchRules is the protocol-bound decision verifier required by BatchBFT.
// A wrapper must keep committee selection and slot timing on that same binding.
type BatchRules interface {
	chain.DecisionVerifier
	CommitteeAt(context.Context, core.Block) (*Committee, error)
	SlotEnd(uint64) (int64, error)
}

func CreateBatch(ctx context.Context, d BatchDeps) (*Batch, error) {
	return openBatch(ctx, d, "", batchLog)
}

// RecoverBatch requires the original F, also after a lost publication ack.
// Never retry recovery by creating an empty journal.
func RecoverBatch(ctx context.Context, d BatchDeps, anchor core.ID) (*Batch, error) {
	if anchor == "" {
		return nil, errors.New("missing BatchBFT recovery anchor")
	}
	return openBatch(ctx, d, anchor, batchLog)
}

func openBatch(ctx context.Context, d BatchDeps, recoverAnchor core.ID, mode logMode) (*Batch, error) {
	if capability.IsNil(d.Protocol) || capability.IsNil(d.Ledger) || capability.IsNil(d.Importer) || d.Skew < 0 {
		return nil, errors.New("invalid BatchBFT batch dependencies")
	}
	if err := core.RequireCompatible(d.Protocol.Protocol(), d.Ledger, d.Importer); err != nil {
		return nil, err
	}
	if d.Ledger.LedgerID() == nil || d.Importer.LedgerID() != d.Ledger.LedgerID() {
		return nil, core.ErrLedgerMismatch
	}
	rules, err := bindRules(d.Protocol)
	if err != nil {
		return nil, err
	}
	return openBoundBatch(ctx, d, recoverAnchor, mode, rules)
}

func bindRules(p BatchProtocol) (BatchRules, error) {
	rules, ok := p.DecisionVerifier().(BatchRules)
	if !ok || capability.IsNil(rules) {
		return nil, errors.New("protocol lacks BatchBFT rules")
	}
	return rules, nil
}

func openBoundBatch(ctx context.Context, d BatchDeps, recoverAnchor core.ID, mode logMode, rules BatchRules) (*Batch, error) {
	if d.Clock == nil {
		d.Clock = time.Now
	}
	if d.Observer != capability.IsNil(d.Signer) {
		return nil, errors.New("BatchBFT voting requires a signer and observation requires none")
	}
	current, pending, err := d.Ledger.Finality(ctx)
	if err != nil {
		return nil, err
	}
	anchor := current.To.ID
	create := recoverAnchor == ""
	if !create {
		anchor = recoverAnchor
	}
	published := anchor == current.From.ID
	if !published && (pending || anchor != current.To.ID) {
		return nil, core.ErrConflict
	}
	// Recheck the handoff against the old committee, never the roster
	// that is about to receive voting authority.
	ctx = composed.WithHistory(ctx, d.Ledger)
	if current.To.Height != 0 {
		old, err := d.Ledger.Block(ctx, current.From.ID)
		if err != nil {
			return nil, err
		}
		if err := rules.VerifyDecision(ctx, old, current); err != nil {
			return nil, err
		}
		id, err := d.Ledger.AncestorAt(ctx, current.To.ID, current.From.Height)
		if err != nil {
			return nil, err
		}
		if id != current.From.ID {
			return nil, core.ErrConflict
		}
	} else if current.From != (chain.Point{}) || len(current.Proof) != 0 || pending {
		return nil, core.ErrConflict
	}
	parent, err := d.Ledger.Block(ctx, anchor)
	if err != nil {
		return nil, err
	}
	c, err := rules.CommitteeAt(ctx, parent)
	if err != nil {
		return nil, err
	}
	expected := current.To
	if published {
		expected = current.From
	}
	if expected != (chain.Point{ID: c.point.Anchor, Height: c.point.F}) {
		return nil, core.ErrConflict
	}
	end, err := rules.SlotEnd(c.point.H)
	if err != nil {
		return nil, err
	}
	b := &Batch{deps: d, rules: rules, start: time.Unix(end, 0).Add(d.Skew), history: historyReader{d.Protocol, d.Ledger}}
	b.journal, err = openLog(ctx, c, Deps{d.DB, d.Signer, b.history}, create, mode)
	if err == nil && mode == hostLog && b.journal.member == Members {
		b.deps.Observer = true
		b.deps.Signer = nil
	}
	if err != nil {
		return nil, err
	}
	st, err := b.Status()
	if err != nil {
		return nil, err
	}
	if published && (!st.Installed || st.Decision.Value != current.To.ID) {
		return nil, ErrConflict
	}
	if !published && st.Decision.Value != "" && !b.journal.hasHistory(st.Decision.Value) {
		if err = b.prepareRecovery(ctx, st.Decision, nil); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (b *Batch) Checkpoint() Checkpoint               { return b.journal.committee.point }
func (b *Batch) Status() (Status, error)              { return b.journal.Status() }
func (b *Batch) History(id core.ID) ([]byte, bool)    { return b.journal.History(id) }
func (b *Batch) Votes(pos Position) []Vote            { return b.journal.Votes(pos) }
func (b *Batch) Signed() []Vote                       { return b.journal.Signed() }
func (b *Batch) Proof(pos Position, id core.ID) Proof { return b.journal.Proof(pos, id) }
func (b *Batch) Receive(ctx context.Context, v Vote) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.journal.Receive(ctx, v); err != nil {
		return err
	}
	return b.afterVote(ctx, v.Phase)
}
func (b *Batch) Accept(ctx context.Context, p Proof) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.journal.Accept(ctx, p); err != nil {
		return err
	}
	return b.afterVote(ctx, p[0].Phase)
}
func (b *Batch) Expire(ctx context.Context, round uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.journal.Expire(ctx, round)
}

// Refresh discovers all complete H histories, even when E extends a different
// branch. After decision only the exact missing history may be added.
func (b *Batch) Refresh(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.refresh(ctx)
}
func (j *Journal) hasHistory(id core.ID) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.state.histories[id]
	return ok
}

func (b *Batch) refresh(ctx context.Context) error {
	st, err := b.Status()
	if err != nil {
		return err
	}
	p := b.Checkpoint()
	ids := []core.ID{st.Decision.Value}
	if st.Decision.Value == "" {
		ids, err = b.deps.Ledger.CandidatesAt(ctx, p.H)
		if err != nil {
			return err
		}
	}
	for _, id := range ids {
		if b.journal.hasHistory(id) {
			continue
		}
		ancestor, err := b.deps.Ledger.AncestorAt(ctx, id, p.F)
		if err != nil {
			return err
		}
		if ancestor != p.Anchor {
			if st.Decision.Value != "" {
				return core.ErrConflict
			}
			continue
		}
		body, err := b.history.collect(ctx, p, id)
		if err != nil {
			return err
		}
		if err = b.journal.SaveHistory(ctx, id, body); err != nil {
			return err
		}
	}
	return nil
}

// Sign chooses the value locally. The caller supplies the exact round and
// phase, e.g. Precommit after POL or expiry of the prevote wait.
func (b *Batch) Sign(ctx context.Context, pos Position) (Vote, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.deps.Observer {
		return Vote{}, errors.New("BatchBFT observer cannot sign")
	}
	if b.deps.Clock().Before(b.start) {
		return Vote{}, errors.New("BatchBFT checkpoint slot has not ended")
	}
	f, pending, err := b.deps.Ledger.Finality(ctx)
	if err != nil {
		return Vote{}, err
	}
	p := b.Checkpoint()
	if pending || f.To != (chain.Point{ID: p.Anchor, Height: p.F}) || p.F > 0 && len(f.Proof) == 0 {
		return Vote{}, core.ErrConflict
	}
	if err = b.refresh(ctx); err != nil {
		return Vote{}, err
	}
	value, err := b.journal.selection(pos)
	if err != nil {
		return Vote{}, err
	}
	return b.journal.Sign(ctx, pos, value)
}

func (j *Journal) selection(pos Position) (core.ID, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := &j.state
	if s.Pending.Phase != 0 && s.Pending.Position == pos {
		return s.Pending.Value, nil
	}
	switch pos.Phase {
	case Proposal:
		return s.proposalValue()
	case Prevote:
		return s.prevote(), nil
	case Precommit:
		return s.precommit(pos.Round), nil
	default:
		return "", errors.New("invalid BatchBFT phase")
	}
}

func (s *state) proposalValue() (core.ID, error) {
	id := s.Valid.Value
	if id == "" {
		id = s.Best
	}
	if _, ok := s.histories[id]; !ok {
		return "", core.ErrNotFound
	}
	return id, nil
}

// A decision can arrive before any of its blocks. Register the exact
// target for normal importer delivery. Recovery repeats this from the log.
func (b *Batch) afterVote(ctx context.Context, phase Phase) error {
	if phase != Precommit {
		return nil
	}
	st, err := b.Status()
	if err != nil || st.Decision.Value == "" || b.journal.hasHistory(st.Decision.Value) {
		return err
	}
	return b.prepareRecovery(ctx, st.Decision, nil)
}

func (b *Batch) certificate(e Evidence) (chain.Decision, error) {
	if e.Value == "" {
		return chain.Decision{}, errors.New("no BatchBFT decision")
	}
	raw, err := wirecodec.Marshal(b.Proof(Position{e.Round, Precommit}, e.Value))
	if err != nil {
		return chain.Decision{}, err
	}
	p := b.Checkpoint()
	return chain.Decision{From: chain.Point{Height: p.F, ID: p.Anchor}, To: chain.Point{Height: p.H, ID: e.Value}, Proof: raw}, nil
}

// PrepareRecovery authorizes a missing suffix in ascending order ending
// at the decided H. Deliver each block through the ordinary importer after
// this call. Supply the suffix again after restart if ancestors are missing.
func (b *Batch) PrepareRecovery(ctx context.Context, suffix []core.Block) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(suffix) == 0 {
		return errors.New("missing BatchBFT recovery suffix")
	}
	st, err := b.Status()
	if err != nil {
		return err
	}
	return b.prepareRecovery(ctx, st.Decision, suffix)
}

// prepareDelivery rechecks a downloaded suffix under the same lock as
// Publish. Another importer may have supplied H while the RPC was in flight.
// Only a matching, acknowledged publication makes the delivery redundant.
func (b *Batch) prepareDelivery(ctx context.Context, suffix []core.Block) (complete bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, err := b.Status()
	if err != nil {
		return false, err
	}
	id := st.Decision.Value
	if id == "" || len(suffix) == 0 || suffix[len(suffix)-1] == nil || suffix[len(suffix)-1].ID() != id {
		return false, core.ErrConflict
	}
	if st.Installed {
		d, pending, err := b.deps.Ledger.Finality(ctx)
		if err != nil {
			return false, err
		}
		if pending {
			return false, core.ErrConflict
		}
		if b.Checkpoint().matchesDecision(d, id) {
			return true, nil
		}
	}
	// The install marker can precede publication. Storage still checks that
	// the current finality point is the original anchor before admission.
	return false, b.prepareRecovery(ctx, st.Decision, suffix)
}

func (p Checkpoint) matchesDecision(d chain.Decision, id core.ID) bool {
	return d.From == (chain.Point{Height: p.F, ID: p.Anchor}) &&
		d.To == (chain.Point{Height: p.H, ID: id}) && len(d.Proof) != 0
}

func (b *Batch) prepareRecovery(ctx context.Context, e Evidence, suffix []core.Block) error {
	ledger, ok := b.deps.Ledger.(chain.DecisionPreparer)
	if !ok {
		if suffix == nil {
			return nil // automatic registration only applies to participating ledgers
		}
		return errors.New("ledger does not support BatchBFT recovery admission")
	}
	d, err := b.certificate(e)
	if err != nil {
		return err
	}
	return ledger.PrepareDecision(ctx, d, suffix)
}

// Publish first persists matching verified data in the journal. A failure
// after this marker requires retry, never a new round or a new journal.
func (b *Batch) Publish(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, err := b.Status()
	if err != nil {
		return err
	}
	e := st.Decision
	if e.Value == "" {
		return errors.New("no BatchBFT decision")
	}
	if err = b.refresh(ctx); err != nil {
		return err
	}
	if err = b.restoreCandidate(ctx, e); err != nil {
		return err
	}
	if err = b.journal.Install(ctx, e.Value); err != nil {
		return err
	}
	d, err := b.certificate(e)
	if err != nil {
		return err
	}
	return b.deps.Importer.InstallDecision(ctx, d)
}
