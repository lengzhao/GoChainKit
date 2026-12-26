package batchbft

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
)

func (f *fixture) closeWithNil(t *testing.T, j *Journal, round uint64) {
	t.Helper()
	for _, v := range f.proof(t, Position{round, Precommit}, "") {
		must(t, j.Receive(t.Context(), v))
	}
}

// Member 0 has no proposal or history when its nil prevote brings round 1
// to 15 mixed votes. The precommit is fixed, possibly only as an intent.
func (f *fixture) fixedNil(t *testing.T, interrupt bool) (*Journal, *faultDB, *countKey, func() *Journal) {
	t.Helper()
	j, db, key, restart := f.disk(t)
	ctx := t.Context()
	f.closeWithNil(t, j, 0)
	must(t, j.Expire(ctx, 0))
	p := Position{1, Prevote}
	for _, v := range f.proof(t, p, "A")[:Quorum-1] {
		must(t, j.Receive(ctx, v))
	}
	_, err := j.Sign(ctx, p, "")
	must(t, err)
	if interrupt {
		db.at, db.committed = 1, true
	}
	_, err = j.Sign(ctx, Position{1, Precommit}, "")
	if interrupt {
		if !errors.Is(err, storage.ErrCommitUnknown) || key.calls != 1 {
			t.Fatal(err, key.calls)
		}
		j = restart()
		if status(t, j).Pending != (Ballot{Position{1, Precommit}, 0, ""}) {
			t.Fatal("lost intent")
		}
	} else {
		must(t, err)
	}
	return j, db, key, restart
}

func (f *fixture) lateInput(t *testing.T, j *Journal, input byte) error {
	t.Helper()
	ctx := t.Context()
	switch input {
	case 'P':
		return j.Receive(ctx, f.vote(t, 1, Position{1, Proposal}, "A"))
	case 'H':
		return j.SaveHistory(ctx, "A", []byte("body-A"))
	case 'Q':
		return j.Accept(ctx, f.proof(t, Position{1, Prevote}, "A"))
	default:
		panic("unknown input")
	}
}

func TestLateLockOrder(t *testing.T) {
	f := setup(t)
	for _, order := range []string{"PHQ", "PQH", "HQP", "QHP", "HPQ", "QPH"} {
		for _, interrupt := range []bool{false, true} {
			name := order + "/signed"
			if interrupt {
				name = order + "/intent"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				j, _, key, restart := f.fixedNil(t, interrupt)
				before, signed, calls := status(t, j), j.Signed(), key.calls
				lock := Evidence{1, "A"}
				for i := range order {
					must(t, f.lateInput(t, j, order[i]))
					s := status(t, j)
					want := Evidence{}
					if i == 2 {
						want = lock
					}
					if s.Lock != want || s.Pending != before.Pending || s.Floor != before.Floor || !slices.Equal(j.Signed(), signed) || key.calls != calls {
						t.Fatalf("after %s: %+v signed=%d calls=%d", order[:i+1], s, len(j.Signed()), key.calls)
					}
				}
				j = restart()
				if s := status(t, j); s.Lock != lock || s.Valid != lock || s.Pending != before.Pending || s.Floor != before.Floor || !slices.Equal(j.Signed(), signed) {
					t.Fatal(s)
				}
				c := Position{1, Precommit}
				_, err := j.Sign(ctx, c, "A")
				reject(t, err)
				if interrupt {
					v, err := j.Sign(ctx, c, "")
					must(t, err)
					if v.Ballot != before.Pending {
						t.Fatal("changed precommit")
					}
				}
				f.closeWithNil(t, j, 1)
				must(t, j.Expire(ctx, 1))
				must(t, j.SaveHistory(ctx, "B", []byte("body-B")))
				must(t, j.Receive(ctx, f.vote(t, 2, Position{2, Proposal}, "B")))
				j = restart()
				next := Position{2, Prevote}
				_, err = j.Sign(ctx, next, "B")
				reject(t, err)
				_, err = j.Sign(ctx, next, "")
				reject(t, err)
				_, err = j.Sign(ctx, next, "A")
				must(t, err)
			})
		}
	}
}

func TestLateLockAtomic(t *testing.T) {
	f := setup(t)
	for _, order := range []string{"PHQ", "PQH", "HQP"} {
		t.Run(order, func(t *testing.T) {
			j, db, key, restart := f.fixedNil(t, true)
			must(t, f.lateInput(t, j, order[0]))
			must(t, f.lateInput(t, j, order[1]))
			before := status(t, j)
			for _, commit := range []bool{false, true} {
				db.at, db.committed = 1, commit
				err := f.lateInput(t, j, order[2])
				if commit && !errors.Is(err, storage.ErrCommitUnknown) || !commit && !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				_, err = j.Status()
				if !errors.Is(err, ErrRecover) {
					t.Fatal(err)
				}
				j = restart()
				s := status(t, j)
				if !commit && s != before {
					t.Fatal("rolled back input changed state", s)
				}
				if commit && (s.Lock != (Evidence{1, "A"}) || s.Floor != before.Floor || s.Pending != before.Pending) {
					t.Fatal("committed input lost lock or intent", s)
				}
			}
			// External nil precommits close the round before the key is retried.
			f.closeWithNil(t, j, 1)
			j = restart()
			if s := status(t, j); s.Lock != (Evidence{1, "A"}) || s.Floor != (Position{1, Closed}) || s.Pending.Phase != 0 || key.calls != 1 {
				t.Fatal(s, key.calls)
			}
		})
	}
}

func TestLateLockRejectsStaleOrInvalid(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	for _, tc := range []string{"old-proof", "old-proposal", "old-history", "wrong-proposal", "invalid", "decision"} {
		t.Run(tc, func(t *testing.T) {
			j, _, key, restart := f.fixedNil(t, false)
			c := Position{1, Precommit}
			stale := map[string]byte{"old-proof": 'Q', "old-proposal": 'P', "old-history": 'H'}
			if last, ok := stale[tc]; ok {
				for _, input := range []byte("PHQ") {
					if input != last {
						must(t, f.lateInput(t, j, input))
					}
				}
				f.closeWithNil(t, j, 1)
				must(t, j.Expire(ctx, 1))
				must(t, f.lateInput(t, j, last))
			}
			switch tc {
			case "wrong-proposal":
				must(t, j.Receive(ctx, f.vote(t, 1, Position{1, Proposal}, "B")))
				for _, input := range []byte("QHP") {
					must(t, f.lateInput(t, j, input))
				}
			case "invalid":
				bad := f.vote(t, 1, Position{1, Proposal}, "A")
				bad.Signature += "x"
				reject(t, j.Receive(ctx, bad))
				must(t, f.lateInput(t, j, 'P'))
				reject(t, j.Accept(ctx, f.proof(t, Position{1, Prevote}, "A")[:Quorum-1]))
				must(t, f.lateInput(t, j, 'Q'))
				reject(t, j.SaveHistory(ctx, "A", []byte("body-B")))
				reject(t, j.SaveHistory(ctx, "A", []byte("bad")))
			case "decision":
				must(t, f.lateInput(t, j, 'Q'))
				must(t, j.Accept(ctx, f.proof(t, c, "A")))
				must(t, f.lateInput(t, j, 'P'))
				must(t, f.lateInput(t, j, 'H'))
				_, err := j.Sign(ctx, c, "")
				reject(t, err)
			}
			s := status(t, j)
			if s.Lock != (Evidence{}) || status(t, restart()) != s || key.calls != 2 {
				t.Fatal(tc, s, key.calls)
			}
		})
	}
}

// Append the exact two legacy records that a node missing the late lock
// could write. The event chain and signature are valid, the vote is not.
func TestLateLockRefusesLegacyVote(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	j, db, key, _ := f.fixedNil(t, false)
	for _, input := range []byte("PQH") {
		must(t, f.lateInput(t, j, input))
	}
	f.closeWithNil(t, j, 1)
	must(t, j.Expire(ctx, 1))
	must(t, j.SaveHistory(ctx, "B", []byte("body-B")))
	must(t, j.Receive(ctx, f.vote(t, 2, Position{2, Proposal}, "B")))
	v := f.vote(t, 0, Position{2, Prevote}, "B")
	must(t, f.Verify(ctx, v))
	head := j.head
	index := binary.BigEndian.Uint64(head[len(head)-8:])
	must(t, db.Update(ctx, func(w storage.Writer) error {
		for _, e := range []event{{Kind: "reserve", Vote: Vote{Ballot: v.Ballot}}, {Kind: "signed", Vote: v}} {
			raw, err := wirecodec.Marshal(e)
			if err != nil {
				return err
			}
			index++
			head = nextHead(head, raw, index)
			if err = w.Put(namespace, eventKey(index), raw); err != nil {
				return err
			}
		}
		return w.Put(namespace, []byte("head"), head)
	}))
	for range 2 {
		_, err := Recover(ctx, f.Committee, Deps{db, key, histories{}})
		if err == nil || !strings.Contains(err.Error(), "prevote violates") || key.calls != 2 {
			t.Fatal(err, key.calls)
		}
	}
	must(t, db.View(ctx, func(r storage.Reader) error {
		stored, err := r.Get(namespace, []byte("head"))
		if err != nil {
			return err
		}
		raw, err := r.Get(namespace, eventKey(index))
		if err != nil {
			return err
		}
		var last event
		if err = wirecodec.Unmarshal(raw, &last); err != nil {
			return err
		}
		if !bytes.Equal(stored, head) || last.Vote != v {
			return errors.New("legacy evidence changed")
		}
		return nil
	}))
}
