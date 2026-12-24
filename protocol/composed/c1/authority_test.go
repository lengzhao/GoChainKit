package c1

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

// Intercept exactly one state key on one anchor. All other data comes
// from the same executed Bolt ledger, including earlier authorization.
type rosterView struct {
	*storage.KVStore
	anchor core.ID
	key    string
	value  []byte
	err    error
}
type rosterState struct {
	core.StateReader
	view *rosterView
}

func (l *rosterView) Snapshot(ctx context.Context, id core.ID) (core.StateReader, error) {
	s, err := l.KVStore.Snapshot(ctx, id)
	if err != nil || l.anchor != id {
		return s, err
	}
	return rosterState{s, l}, nil
}
func (s rosterState) Get(ctx context.Context, key []byte) ([]byte, error) {
	if string(key) == s.view.key {
		return s.view.value, s.view.err
	}
	return s.StateReader.Get(ctx, key)
}

func TestHandoffAuthorityReads(t *testing.T) {
	x := newElections(t)
	ctx := x.ctx
	ioErr := errors.New("roster read failed")
	miss := fmt.Errorf("wrapped: %w", errors.Join(core.ErrNotFound, core.ErrNotFound))
	for _, tc := range []struct {
		f   uint64
		key string
	}{{215, shard.MembersKey}, {239, shard.PendingKey}, {263, shard.MembersKey}} {
		id := x.advance(tc.f)
		l := &rosterView{KVStore: x.ledger, anchor: id, key: tc.key}
		// At F215 the active key is legitimately absent, with the new
		// committee pending. At F239 and F263 the selected key is present.
		voter := func(t *testing.T, term int) (*Batch, error) {
			d := x.deps
			d.Ledger = l
			d.Signer = x.rosters[term].keys[0]
			db, err := backend.NewMemory().Open(ctx)
			must(t, err)
			t.Cleanup(func() { must(t, db.Close()) })
			d.DB = db
			return CreateBatch(ctx, d)
		}
		for name, fault := range map[string]error{
			"io":    ioErr,
			"mixed": fmt.Errorf("state: %w", errors.Join(miss, ioErr)),
			"local": &replication.LocalServiceError{Cause: core.ErrNotFound},
		} {
			t.Run(fmt.Sprintf("F%d/%s", tc.f, name), func(t *testing.T) {
				l.err = fault
				for term := range 2 {
					b, err := voter(t, term)
					if b != nil {
						v, signErr := b.Sign(ctx, Position{0, Prevote})
						t.Errorf("term %d opened H%d, signed=%v err=%v", term, b.Checkpoint().H, v.Signature != "", signErr)
					}
					if !errors.Is(err, fault) {
						t.Errorf("term %d lost fault: %v", term, err)
					}
				}
				st, err := l.Snapshot(ctx, id)
				must(t, err)
				_, err = system.ReadGoverned(ctx, st)
				must(t, st.Close())
				if !errors.Is(err, fault) {
					t.Errorf("model lost fault: %v", err)
				}
			})
		}
		if tc.f == 215 {
			l.err = miss
		} else {
			l.key = ""
		}
		term := int((tc.f + 1) / 240)
		_, err := voter(t, 1-term)
		reject(t, err)
		b, err := voter(t, term)
		must(t, err)
		v, err := b.Sign(ctx, Position{0, Prevote})
		must(t, err)
		must(t, x.Committee.Verify(ctx, v))
	}

	// Even a correct proof must not be served on a failed authority read.
	p := x.batch.Checkpoint()
	x.advance(287)
	l := &rosterView{KVStore: x.ledger, anchor: p.Anchor, key: shard.MembersKey, err: errors.Join(core.ErrNotFound, ioErr)}
	r := &Reactor{batch: x.batch, deps: ReactorDeps{Ledger: l, Protocol: x.deps.Protocol}}
	r.inbound, r.failInbound = context.WithCancelCause(ctx)
	defer r.failInbound(nil)
	anchor, err := x.ledger.Block(ctx, p.Anchor)
	must(t, err)
	c, err := x.deps.Protocol.DecisionVerifier().(batchRules).CommitteeAt(composed.WithHistory(ctx, x.ledger), anchor)
	must(t, err)
	raw, err := r.serveArchive(ctx, query{H: p.H, Instance: c.id})
	if raw != nil || !errors.Is(err, ioErr) || !errors.Is(context.Cause(r.inbound), ioErr) {
		t.Fatalf("archive returned %d bytes, err=%v cause=%v", len(raw), err, context.Cause(r.inbound))
	}
}

type authorityBase = composed.Protocol
type authorityProtocol struct {
	*authorityBase
	verifier chain.DecisionVerifier
}

func (p authorityProtocol) DecisionVerifier() chain.DecisionVerifier { return p.verifier }

type narrowAuthority struct {
	chain.DecisionVerifier
	batchRules
}
type authorityAt interface {
	VerifyDecisionAt(context.Context, core.LedgerReader, core.Block, chain.Decision) error
}
type fullAuthority struct {
	narrowAuthority
	authorityAt
}

func TestHandoffAuthorityWrapper(t *testing.T) {
	x := newElections(t)
	id := x.advance(239)
	tip := x.extend(id, 24, true)
	x.check(tip, id, false)
	ctx := x.ctx
	p := x.batch.Checkpoint()
	old := *x.rosters[0]
	old.set.ID, old.set.Anchor = shard.SetID(old.set.Members), id
	var err error
	old.Committee, err = NewCommittee(p, old.set, suite.Verifier{})
	must(t, err)
	pin := poa.WithSet(ctx, old.set.Members)
	cert := func(f *fixture) chain.Decision {
		raw, err := wirecodec.Marshal(f.proof(t, Position{0, Precommit}, tip))
		must(t, err)
		return chain.Decision{From: chain.Point{ID: id, Height: 239}, To: chain.Point{ID: tip, Height: 263}, Proof: raw}
	}
	wrong, right := cert(&old), cert(x.fixture)
	v := x.deps.Protocol.DecisionVerifier()
	anchor, err := x.ledger.Block(ctx, id)
	must(t, err)
	reject(t, v.VerifyDecision(composed.WithHistory(pin, x.ledger), anchor, wrong))
	t.Run("no-view", func(t *testing.T) {
		reject(t, v.VerifyDecision(pin, anchor, wrong))
	})
	t.Run("segment", func(t *testing.T) {
		reject(t, v.VerifySegment(pin, x.ledger, wrong))
	})
	must(t, x.ledger.Stop(ctx))
	narrow := narrowAuthority{v, v.(batchRules)}
	open := func(v chain.DecisionVerifier) (*storage.KVStore, error) {
		return storage.NewKV(x.config, storage.KVDeps{Protocol: authorityProtocol{x.protocols[0], v}, Backend: x.chainDB})
	}
	// A wrapper exposing only the original methods used to authorize both
	// admission and publication with the local pin, despite an executed F239.
	t.Run("missing-method", func(t *testing.T) {
		l, err := open(narrow)
		if err != nil {
			if !strings.Contains(err.Error(), "VerifyDecisionAt") {
				t.Fatal(err)
			}
			return
		}
		must(t, l.Start(pin))
		defer l.Stop(ctx)
		prepare := l.PrepareDecision(pin, wrong, nil)
		_, publish := l.PublishDecision(pin, wrong)
		f, _, err := l.Finality(ctx)
		must(t, err)
		t.Fatalf("missing method accepted: Prepare=%v Publish=%v F=%d", prepare, publish, f.To.Height)
	})
	full := fullAuthority{narrow, v.(authorityAt)}
	l, err := open(full)
	must(t, err)
	must(t, l.Start(pin))
	defer l.Stop(ctx)
	reject(t, l.PrepareDecision(pin, wrong, nil))
	_, err = l.PublishDecision(pin, wrong)
	reject(t, err)
	f, _, err := l.Finality(ctx)
	must(t, err)
	if f.To.ID != id {
		t.Fatal("old roster advanced F")
	}
	must(t, l.PrepareDecision(pin, right, nil))
	_, err = l.PublishDecision(pin, right)
	must(t, err)
	b, err := l.Block(ctx, tip)
	must(t, err)
	bad := &rosterView{KVStore: l, anchor: tip, key: shard.MembersKey, value: shard.EncodeActive(2, old.set.Members)}
	_, err = full.CommitteeAt(composed.WithHistory(pin, bad), b)
	if err == nil || !strings.Contains(err.Error(), "within a term") {
		t.Fatalf("mid-term roster change: %v", err)
	}
	// A ledger reader that hides the ancestor index must not silently
	// bypass the comparison with the term's first authorization.
	_, err = full.CommitteeAt(composed.WithHistory(pin, struct{ core.LedgerReader }{bad}), b)
	reject(t, err)
	must(t, l.Stop(ctx))
	reopened, err := open(full)
	must(t, err)
	must(t, reopened.Start(pin))
	defer reopened.Stop(ctx)
	f, pending, err := reopened.Finality(ctx)
	must(t, err)
	if pending || f.To != right.To {
		t.Fatal("lost verified handoff")
	}
}
