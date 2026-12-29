package batchbft

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

// rollback after callback, or lose acknowledgement after durable commit
type faultDB struct {
	storage.Database
	at        int
	committed bool
}

var interrupted = errors.New("interrupted")

func (d *faultDB) Update(ctx context.Context, fn func(storage.Writer) error) error {
	d.at--
	if d.at != 0 {
		return d.Database.Update(ctx, fn)
	}
	if d.committed {
		if err := d.Database.Update(ctx, fn); err != nil {
			return err
		}
		return storage.ErrCommitUnknown
	}
	return d.Database.Update(ctx, func(w storage.Writer) error {
		if err := fn(w); err != nil {
			return err
		}
		return interrupted
	})
}

type countKey struct {
	signer.Signer
	calls int
	fail  bool
}

func (k *countKey) Sign(ctx context.Context, d signer.Domain, p []byte) ([]byte, error) {
	k.calls++
	if k.fail {
		return nil, interrupted
	}
	return k.Signer.Sign(ctx, d, p)
}

func (f *fixture) disk(t *testing.T) (*Journal, *faultDB, *countKey, func() *Journal) {
	ctx := t.Context()
	b, err := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "votes.db")})
	must(t, err)
	db := &faultDB{}
	db.Database, err = b.Open(ctx)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	key := &countKey{Signer: f.keys[0]}
	d := Deps{db, key, histories{}}
	_, err = Recover(ctx, f.Committee, d)
	reject(t, err)
	j, err := Create(ctx, f.Committee, d)
	must(t, err)
	_, err = Create(ctx, f.Committee, d)
	reject(t, err)
	return j, db, key, func() *Journal {
		t.Helper()
		must(t, db.Close())
		db.Database, err = b.Open(ctx)
		must(t, err)
		next, e := Recover(ctx, f.Committee, d)
		must(t, e)
		return next
	}
}

func (f *fixture) prepare(t *testing.T, j *Journal) {
	ctx := t.Context()
	must(t, j.SaveHistory(ctx, "A", []byte("body-A")))
	_, err := j.Sign(ctx, Position{0, Proposal}, "A")
	must(t, err)
	_, err = j.Sign(ctx, Position{0, Prevote}, "A")
	must(t, err)
	must(t, j.Accept(ctx, f.proof(t, Position{0, Prevote}, "A")))
}

func TestSigningInterruptions(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	pos := Position{0, Precommit}
	for _, tc := range []struct {
		name            string
		at              int
		commit, failKey bool
		calls           int
	}{
		{"before-intent-commit", 1, false, false, 0},
		{"after-intent-before-key", 1, true, false, 0},
		{"key-error", 0, false, true, 1},
		{"after-key-before-commit", 2, false, false, 1},
		{"after-signature-commit", 2, true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, db, key, restart := f.disk(t)
			f.prepare(t, j)
			db.at, db.committed, key.fail = tc.at, tc.commit, tc.failKey
			v, err := j.Sign(ctx, pos, "A")
			reject(t, err)
			if v != (Vote{}) || key.calls != 2+tc.calls {
				t.Fatal(v, key.calls)
			}
			if _, err = j.Status(); !errors.Is(err, ErrRecover) {
				t.Fatal(err)
			}
			j = restart()
			s := status(t, j)
			if s.Valid != (Evidence{0, "A"}) || len(j.Proof(Position{0, Prevote}, "A")) != 16 {
				t.Fatal(s)
			}
			if tc.at == 1 && !tc.commit {
				if s.Lock.Value != "" || s.Pending.Phase != 0 {
					t.Fatal(s)
				}
			} else if s.Lock != (Evidence{0, "A"}) {
				t.Fatal(s)
			}
			_, err = j.Sign(ctx, Position{0, Prevote}, "A")
			reject(t, err)
			_, err = j.Sign(ctx, pos, "")
			reject(t, err)
			key.fail = false
			if tc.at == 2 && tc.commit {
				if len(j.Signed()) != 3 || s.Pending.Phase != 0 {
					t.Fatal(s)
				}
				_, err = j.Sign(ctx, pos, "A")
				reject(t, err)
			} else {
				if (tc.at != 1 || tc.commit) && s.Pending != (Ballot{pos, 0, "A"}) {
					t.Fatal(s)
				}
				_, err = j.Sign(ctx, pos, "A")
				must(t, err)
			}
			j = restart()
			if len(j.Signed()) != 3 || status(t, j).Lock != (Evidence{0, "A"}) {
				t.Fatal(status(t, j))
			}
			must(t, f.Verify(ctx, j.Signed()[2]))
			body, ok := j.History("A")
			if !ok || string(body) != "body-A" {
				t.Fatal("lost history")
			}
			for _, v := range f.proof(t, pos, "") {
				must(t, j.Receive(ctx, v))
			}
			must(t, j.Expire(ctx, 0))
			j = restart()
			_, err = j.Sign(ctx, Position{1, Prevote}, "")
			reject(t, err)
			_, err = j.Sign(ctx, Position{1, Prevote}, "A")
			must(t, err)
			must(t, j.Accept(ctx, f.proof(t, Position{1, Prevote}, "")))
			if status(t, restart()).Lock.Value != "" {
				t.Fatal("new nil POL did not unlock")
			}
		})
	}
}

func TestDecisionInterruptions(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	p := f.proof(t, Position{0, Precommit}, "A")
	for _, committed := range []bool{false, true} {
		j, db, key, restart := f.disk(t)
		db.at, db.committed = 1, committed
		reject(t, j.Accept(ctx, p))
		j = restart()
		if (status(t, j).Decision.Value == "A") != committed {
			t.Fatal(status(t, j))
		}
		if !committed {
			must(t, j.Accept(ctx, p))
		}
		reject(t, j.Install(ctx, "A"))
		db.at = 1
		reject(t, j.SaveHistory(ctx, "A", []byte("body-A")))
		j = restart()
		if _, ok := j.History("A"); ok != committed {
			t.Fatal("history commit")
		}
		if !committed {
			must(t, j.SaveHistory(ctx, "A", []byte("body-A")))
		}
		db.at = 1
		reject(t, j.Install(ctx, "A"))
		j = restart()
		s := status(t, j)
		if s.Installed != committed || s.Decision != (Evidence{0, "A"}) {
			t.Fatal(s)
		}
		must(t, j.Install(ctx, "A"))
		j = restart()
		if !status(t, j).Installed || !slices.Equal(j.Proof(p[0].Position, "A"), p) {
			t.Fatal(status(t, j))
		}
		_, err := j.Sign(ctx, Position{0, Proposal}, "B")
		reject(t, err)
		if key.calls != 0 {
			t.Fatal("signed after decision")
		}
	}
}

func TestRecoveryBindingAndStaleWriter(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	j := f.memory(t)
	stale, err := Recover(ctx, f.Committee, j.deps)
	must(t, err)
	_, err = j.Sign(ctx, Position{0, Proposal}, "A")
	must(t, err)
	_, err = stale.Sign(ctx, Position{0, Proposal}, "B")
	if !errors.Is(err, ErrRecover) {
		t.Fatal(err)
	}
	d := j.deps
	d.Signer = f.keys[1]
	_, err = Recover(ctx, f.Committee, d)
	reject(t, err)
	point := f.point
	point.Term++
	other, err := NewCommittee(point, f.set, f.verify)
	must(t, err)
	_, err = Recover(ctx, other, j.deps)
	reject(t, err)
	must(t, d.DB.Update(ctx, func(w storage.Writer) error { return w.Delete(namespace, eventKey(2)) }))
	_, err = Recover(ctx, f.Committee, j.deps)
	reject(t, err)
	_, err = Create(ctx, f.Committee, j.deps)
	reject(t, err)
}

func TestConcurrentSign(t *testing.T) {
	ctx := t.Context()
	j := setup(t).memory(t)
	var group sync.WaitGroup
	var votes [32]Vote
	for i := range votes {
		group.Go(func() { votes[i], _ = j.Sign(ctx, Position{0, Proposal}, []core.ID{"A", "B"}[i%2]) })
	}
	group.Wait()
	count := 0
	for _, v := range votes {
		if v.Signature != "" {
			count++
		}
	}
	if count != 1 || len(j.Signed()) != 1 {
		t.Fatal(count)
	}
}

func TestEarlyProposalAndSkippedPositions(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	j := f.memory(t)
	must(t, j.SaveHistory(ctx, "A", []byte("body-A")))
	must(t, j.SaveHistory(ctx, "B", []byte("body-B")))
	pos := Position{2, Proposal}
	must(t, j.Receive(ctx, f.vote(t, 2, pos, "A")))
	p := f.proof(t, Position{2, Prevote}, "A")
	for _, v := range p[:14] {
		must(t, j.Receive(ctx, v))
	}
	must(t, j.Receive(ctx, f.vote(t, 14, Position{2, Prevote}, "B")))
	must(t, j.Receive(ctx, f.vote(t, 15, Position{2, Precommit}, "A")))
	if status(t, j).Floor.Round != 0 {
		t.Fatal("mixed phases or duplicate identity advanced round")
	}
	must(t, j.Receive(ctx, f.vote(t, 15, Position{2, Prevote}, "B")))
	j, err := Recover(ctx, f.Committee, j.deps)
	must(t, err)
	s := status(t, j)
	if s.Proposal != "A" || s.Best != "B" || s.Floor.Round != 2 {
		t.Fatal(s)
	}
	_, err = j.Sign(ctx, Position{0, Proposal}, "A")
	reject(t, err)
	_, err = j.Sign(ctx, Position{2, Prevote}, "A")
	reject(t, err)
	_, err = j.Sign(ctx, Position{2, Prevote}, "")
	must(t, err)
	_, err = j.Sign(ctx, Position{2, Precommit}, "")
	must(t, err)
	must(t, j.Receive(ctx, p[14]))
	if status(t, j).Lock != (Evidence{2, "A"}) {
		t.Fatal("late POL missing")
	}
	for _, vote := range f.proof(t, Position{3, Precommit}, "") {
		must(t, j.Receive(ctx, vote))
	}
	j, err = Recover(ctx, f.Committee, j.deps)
	must(t, err)
	if status(t, j).Floor != (Position{3, Closed}) || status(t, j).Lock.Value != "A" {
		t.Fatal(status(t, j))
	}
	_, err = j.Sign(ctx, Position{3, Prevote}, "A")
	reject(t, err)
}

func TestOldDecisionPreemptsUnfinishedSignature(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	j, db, key, restart := f.disk(t)
	must(t, j.Accept(ctx, f.proof(t, Position{21, Prevote}, "")))
	db.at, db.committed = 1, true
	pos := Position{21, Proposal}
	_, err := j.Sign(ctx, pos, "B")
	reject(t, err)
	j = restart()
	if status(t, j).Pending.Position != pos {
		t.Fatal(status(t, j))
	}
	stale := restart()
	old := Position{1, Precommit}
	must(t, j.Receive(ctx, f.vote(t, 15, old, "")))
	must(t, j.Accept(ctx, f.proof(t, old, "A")))
	_, err = stale.Sign(ctx, pos, "B")
	reject(t, err)
	j = restart()
	s := status(t, j)
	if s.Decision != (Evidence{1, "A"}) || s.Pending.Phase != 0 || s.Floor != pos {
		t.Fatal(s)
	}
	_, err = j.Sign(ctx, pos, "B")
	reject(t, err)
	_, err = j.Sign(ctx, Position{21, Prevote}, "")
	reject(t, err)
	_, err = j.Sign(ctx, Position{21, Precommit}, "")
	reject(t, err)
	if key.calls != 0 {
		t.Fatal("called key after decision")
	}
}

func TestUnknownHistoryAndPriorPOL(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	j := f.memory(t)
	_, err := j.Sign(ctx, Position{0, Proposal}, "A")
	must(t, err)
	_, err = j.Sign(ctx, Position{0, Prevote}, "A")
	reject(t, err)
	must(t, j.Accept(ctx, f.proof(t, Position{0, Prevote}, "A")))
	_, err = j.Sign(ctx, Position{0, Precommit}, "A")
	reject(t, err)
	_, err = j.Sign(ctx, Position{0, Precommit}, "")
	must(t, err)
	if status(t, j).Lock.Value != "" {
		t.Fatal("locked without data")
	}
	must(t, j.SaveHistory(ctx, "B", []byte("body-B")))
	for _, v := range f.proof(t, Position{0, Precommit}, "") {
		must(t, j.Receive(ctx, v))
	}
	must(t, j.Expire(ctx, 0))
	// Keep A missing through expiry to isolate the prior-POL exemption.
	// In-round delivery instead requires a lock (TestLateLockOrder).
	must(t, j.SaveHistory(ctx, "A", []byte("body-A")))
	j, err = Recover(ctx, f.Committee, j.deps)
	must(t, err)
	must(t, j.Receive(ctx, f.vote(t, 1, Position{1, Proposal}, "A")))
	if s := status(t, j); s.Lock.Value != "" || s.Best != "B" || s.Valid != (Evidence{0, "A"}) {
		t.Fatal("expected prior POL without a retroactive lock", s)
	}
	_, err = j.Sign(ctx, Position{1, Prevote}, "A")
	must(t, err)
}

func TestRetransmissionAndAtomicProof(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	j := f.memory(t)
	pos := Position{1, Precommit}
	p := f.proof(t, pos, "A")
	bad := slices.Clone(p)
	bad[14].Signature += "x"
	reject(t, j.Accept(ctx, bad))
	if len(j.Votes(pos)) != 0 {
		t.Fatal("partial proof recorded")
	}
	must(t, j.Accept(ctx, p))
	must(t, j.SaveHistory(ctx, "A", []byte("body-A")))
	must(t, j.Install(ctx, "A"))
	head := slices.Clone(j.head)
	must(t, j.Receive(ctx, p[0]))
	must(t, j.Accept(ctx, p))
	reject(t, j.Accept(ctx, bad))
	reject(t, j.Receive(ctx, bad[14]))
	must(t, j.SaveHistory(ctx, "A", []byte("body-A")))
	must(t, j.Install(ctx, "A"))
	if !slices.Equal(head, j.head) {
		t.Fatal("retransmission appended duplicate records")
	}
}

// A durable precommit intent fixes the vote even if the key has not yet
// returned a signature. A later POL must take effect before any retry.
func TestLatePOLAfterNilPrecommit(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	p, c := Position{0, Prevote}, Position{0, Precommit}
	proof := f.proof(t, p, "A")
	for _, tc := range []struct {
		name   string
		at     int // interrupt the intent (1) or signature (2) transaction
		resume bool
	}{
		{"committed", 0, false},
		{"before-key/resume", 1, true},
		{"before-key/external-close", 1, false},
		{"after-key/resume", 2, true},
		{"after-key/external-close", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, db, key, restart := f.disk(t)
			must(t, j.SaveHistory(ctx, "A", []byte("body-A")))
			_, err := j.Sign(ctx, Position{0, Proposal}, "A")
			must(t, err)
			_, err = j.Sign(ctx, p, "A")
			must(t, err)
			for _, v := range proof[:13] {
				must(t, j.Receive(ctx, v))
			}
			must(t, j.Receive(ctx, f.vote(t, 16, p, "")))
			db.at, db.committed = tc.at, tc.at == 1
			_, err = j.Sign(ctx, c, "")
			var pending Ballot
			if tc.at == 0 {
				must(t, err)
			} else {
				pending = Ballot{c, 0, ""}
				if tc.at == 1 && (!errors.Is(err, storage.ErrCommitUnknown) || key.calls != 2) ||
					tc.at == 2 && (!errors.Is(err, interrupted) || key.calls != 3) {
					t.Fatal(err, key.calls)
				}
			}

			j = restart()
			before := status(t, j)
			if before.Pending != pending || before.Lock.Value != "" || before.Valid.Value != "" {
				t.Fatal(before)
			}
			must(t, j.Receive(ctx, proof[13]))
			locked := Evidence{0, "A"}
			after := status(t, j)
			if after.Lock != locked || after.Valid != locked || after.Pending != pending || after.Floor != before.Floor {
				t.Errorf("late POL changed intent or missed lock: %+v", after)
			}
			j = restart()
			if status(t, j) != after {
				t.Fatal("replay diverged from live state")
			}
			_, err = j.Sign(ctx, c, "A")
			reject(t, err)
			_, err = j.Sign(ctx, p, "A")
			reject(t, err)
			if tc.resume {
				v, err := j.Sign(ctx, c, "")
				must(t, err)
				if v.Ballot != pending {
					t.Fatal(v)
				}
			}
			for _, v := range f.proof(t, c, "") {
				must(t, j.Receive(ctx, v))
			}
			j = restart()
			s := status(t, j)
			if s.Floor != (Position{0, Closed}) || s.Pending.Phase != 0 || s.Lock != locked {
				t.Errorf("after close: %+v", s)
			}
			_, err = j.Sign(ctx, c, "")
			reject(t, err)
			must(t, j.Expire(ctx, 0))
			j = restart()
			next := Position{1, Prevote}
			_, err = j.Sign(ctx, next, "")
			reject(t, err)
			must(t, j.SaveHistory(ctx, "B", []byte("body-B")))
			must(t, j.Receive(ctx, f.vote(t, 1, Position{1, Proposal}, "B")))
			_, err = j.Sign(ctx, next, "B")
			reject(t, err)
			_, err = j.Sign(ctx, next, "A")
			must(t, err)
		})
	}
}

func TestPendingPrecommitWithoutHistoryThenDecision(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	j, db, key, restart := f.disk(t)
	p, c := Position{0, Prevote}, Position{0, Precommit}
	_, err := j.Sign(ctx, Position{0, Proposal}, "A")
	must(t, err)
	_, err = j.Sign(ctx, p, "")
	must(t, err)
	proof := f.proof(t, p, "A")
	for _, v := range proof[:14] {
		must(t, j.Receive(ctx, v))
	}
	db.at = 2
	_, err = j.Sign(ctx, c, "")
	if !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	j = restart()
	must(t, j.Accept(ctx, proof))
	j = restart()
	s := status(t, j)
	if s.Lock.Value != "" || s.Valid != (Evidence{0, "A"}) || s.Pending != (Ballot{c, 0, ""}) {
		t.Fatal(s)
	}
	must(t, j.Accept(ctx, f.proof(t, c, "A")))
	j = restart()
	s = status(t, j)
	if s.Decision != (Evidence{0, "A"}) || s.Pending.Phase != 0 || s.Lock.Value != "" {
		t.Fatal(s)
	}
	_, err = j.Sign(ctx, c, "")
	reject(t, err)
	if key.calls != 3 {
		t.Fatal("called key after decision")
	}
}

func TestSignerRotationPreservesPendingIntent(t *testing.T) {
	f := setup(t)
	j, _, key, restart := f.disk(t)
	f.prepare(t, j)
	pos := Position{0, Precommit}
	key.Signer = f.keys[1]
	_, err := j.Sign(t.Context(), pos, "A")
	reject(t, err)
	if key.calls != 2 {
		t.Fatal("called a different committee member")
	}
	key.Signer = f.keys[0]
	j = restart()
	if j.state.Pending.Position != pos || j.state.Pending.Value != "A" {
		t.Fatal("lost reserved vote")
	}
	_, err = j.Sign(t.Context(), pos, "A")
	must(t, err)
	if key.calls != 3 {
		t.Fatal("did not resume exactly once")
	}
}
