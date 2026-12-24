package c1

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
	core.LedgerReader
	AncestorAt(context.Context, core.ID, uint64) (core.ID, error)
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
	DB       storage.Database
	Clock    func() time.Time
	Skew     time.Duration
}

// Batch owns the sole active journal for one member and one checkpoint.
// Its host supplies timers and delivers verified/imported blocks before voting.
type Batch struct {
	mu      sync.Mutex
	deps    BatchDeps
	journal *Journal
	history historyReader
	start   time.Time
}

type batchRules interface {
	CommitteeAt(context.Context, core.Block) (*Committee, error)
	SlotEnd(uint64) (int64, error)
}

func CreateBatch(ctx context.Context, d BatchDeps) (*Batch, error) {
	return openBatch(ctx, d, "")
}

// RecoverBatch requires the original F, also after a lost publication ack.
// Never retry recovery by creating an empty journal.
func RecoverBatch(ctx context.Context, d BatchDeps, anchor core.ID) (*Batch, error) {
	if anchor == "" {
		return nil, errors.New("missing C1 recovery anchor")
	}
	return openBatch(ctx, d, anchor)
}

func openBatch(ctx context.Context, d BatchDeps, recoverAnchor core.ID) (*Batch, error) {
	if capability.IsNil(d.Protocol) || capability.IsNil(d.Ledger) || capability.IsNil(d.Importer) || d.Skew < 0 {
		return nil, errors.New("invalid C1 batch dependencies")
	}
	if err := core.RequireCompatible(d.Protocol.Protocol(), d.Ledger, d.Importer); err != nil {
		return nil, err
	}
	if d.Ledger.LedgerID() == nil || d.Importer.LedgerID() != d.Ledger.LedgerID() {
		return nil, core.ErrLedgerMismatch
	}
	rules, ok := d.Protocol.DecisionVerifier().(batchRules)
	if !ok {
		return nil, errors.New("protocol lacks C1 rules")
	}
	if d.Clock == nil {
		d.Clock = time.Now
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
	parent, err := d.Ledger.Block(ctx, anchor)
	if err != nil {
		return nil, err
	}
	c, err := rules.CommitteeAt(ctx, parent)
	if err != nil {
		return nil, err
	}
	end, err := rules.SlotEnd(c.point.H)
	if err != nil {
		return nil, err
	}
	b := &Batch{deps: d, start: time.Unix(end, 0).Add(d.Skew), history: historyReader{d.Protocol, d.Ledger}}
	b.journal, err = open(ctx, c, Deps{d.DB, d.Signer, b.history}, create)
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
	return b.journal.Receive(ctx, v)
}
func (b *Batch) Accept(ctx context.Context, p Proof) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.journal.Accept(ctx, p)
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
	if b.deps.Clock().Before(b.start) {
		return Vote{}, errors.New("C1 checkpoint slot has not ended")
	}
	f, pending, err := b.deps.Ledger.Finality(ctx)
	if err != nil {
		return Vote{}, err
	}
	if pending || f.To.ID != b.Checkpoint().Anchor {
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
		if s.Valid.Value != "" {
			if _, ok := s.histories[s.Valid.Value]; !ok {
				return "", core.ErrNotFound
			}
			return s.Valid.Value, nil
		}
		if s.Best == "" {
			return "", core.ErrNotFound
		}
		return s.Best, nil
	case Prevote:
		return s.prevote(), nil
	case Precommit:
		return s.precommit(pos.Round), nil
	default:
		return "", errors.New("invalid C1 phase")
	}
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
		return errors.New("no C1 decision")
	}
	if err = b.refresh(ctx); err != nil {
		return err
	}
	if err = b.journal.Install(ctx, e.Value); err != nil {
		return err
	}
	raw, err := wirecodec.Marshal(b.Proof(Position{e.Round, Precommit}, e.Value))
	if err != nil {
		return err
	}
	p := b.Checkpoint()
	return b.deps.Importer.InstallDecision(ctx, chain.Decision{From: chain.Point{Height: p.F, ID: p.Anchor}, To: chain.Point{Height: p.H, ID: e.Value}, Proof: raw})
}
