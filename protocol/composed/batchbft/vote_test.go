package batchbft

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"slices"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func reject(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("unexpected success")
	}
}

type fixture struct {
	*Committee
	set  validator.Set
	keys [Members]suite.Key
}

func setup(t *testing.T) *fixture {
	f := &fixture{set: validator.Set{ID: "set", Anchor: "genesis"}}
	for i := range f.keys {
		k := suite.Key(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(i + 1)}, 32)))
		pub, err := k.PublicKey(t.Context())
		must(t, err)
		f.keys[i] = k
		f.set.Members = append(f.set.Members, validator.Member{ID: core.ID(string([]byte{byte(i + 128)})), Key: pub})
	}
	p := Checkpoint{Version: "v1", Platform: [32]byte{1}, Shard: 1, Chain: "chain", Anchor: f.set.Anchor, H: 23}
	c, err := NewCommittee(p, f.set, suite.Verifier{})
	must(t, err)
	f.Committee = c
	return f
}

func (f *fixture) vote(t *testing.T, n uint8, pos Position, id core.ID) Vote {
	t.Helper()
	b := Ballot{pos, n, id}
	d, p, err := f.message(b)
	must(t, err)
	sig, err := f.keys[n].Sign(t.Context(), d, p)
	must(t, err)
	return Vote{b, string(sig)}
}

func (f *fixture) proof(t *testing.T, pos Position, id core.ID) Proof {
	t.Helper()
	p := make(Proof, Quorum)
	for i := range p {
		p[i] = f.vote(t, uint8(i+1), pos, id)
	}
	return p
}

// Stand-in for the future PoA execution adapter. The caller's claimed ID
// cannot make a different (even otherwise valid) history pass.
type histories struct{}

func (histories) VerifyHistory(_ context.Context, _ Checkpoint, b []byte) (core.ID, uint64, error) {
	switch string(b) {
	case "body-A":
		return "A", 21, nil
	case "body-B":
		return "B", 23, nil
	}
	return "", 0, errors.New("invalid history")
}

func (f *fixture) memory(t *testing.T) *Journal {
	db, err := backend.NewMemory().Open(t.Context())
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	j, err := Create(t.Context(), f.Committee, Deps{db, f.keys[0], histories{}})
	must(t, err)
	return j
}

func status(t *testing.T, j *Journal) Status {
	t.Helper()
	s, err := j.Status()
	must(t, err)
	return s
}

func TestProofIsolation(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	pos := Position{2, Precommit}
	p := f.proof(t, pos, "A")
	must(t, f.VerifyProof(ctx, p))
	reject(t, f.VerifyProof(ctx, p[:Quorum-1]))
	reject(t, f.VerifyProof(ctx, f.proof(t, pos, "")))
	must(t, f.VerifyProof(ctx, f.proof(t, Position{2, Prevote}, "")))
	for _, bad := range []Vote{
		p[0], f.vote(t, 16, Position{3, Precommit}, "A"), f.vote(t, 16, Position{2, Prevote}, "A"),
		f.vote(t, 16, pos, "B"), f.vote(t, 16, pos, ""),
	} {
		reject(t, f.VerifyProof(ctx, append(slices.Clone(p), bad)))
	}
	for _, change := range []func(*Vote){
		func(v *Vote) { v.Member = 16 }, func(v *Vote) { v.Member = Members },
		func(v *Vote) { v.Signature += "x" }, func(v *Vote) { v.Phase = Prevote },
		func(v *Vote) { v.Round++ }, func(v *Vote) { v.Value = "B" },
	} {
		v := p[0]
		change(&v)
		reject(t, f.Verify(ctx, v))
	}
	for _, change := range []func(*Checkpoint, *validator.Set){
		func(c *Checkpoint, _ *validator.Set) { c.Version = "v2" },
		func(c *Checkpoint, _ *validator.Set) { c.Chain = "other" },
		func(c *Checkpoint, _ *validator.Set) { c.Term++ },
		func(c *Checkpoint, _ *validator.Set) { c.Platform[0]++ },
		func(c *Checkpoint, _ *validator.Set) { c.Shard++ },
		func(c *Checkpoint, _ *validator.Set) { c.F, c.H = 23, 47 },
		func(c *Checkpoint, s *validator.Set) { c.Anchor, s.Anchor = "other", "other" },
		func(_ *Checkpoint, s *validator.Set) { s.ID = "other" },
		func(_ *Checkpoint, s *validator.Set) { s.Members[19], s.Members[20] = s.Members[20], s.Members[19] },
	} {
		point, set := f.point, f.set
		set.Members = slices.Clone(set.Members)
		change(&point, &set)
		c, err := NewCommittee(point, set, suite.Verifier{})
		must(t, err)
		reject(t, c.VerifyProof(ctx, p))
	}
	for _, change := range []func(*validator.Set){
		func(s *validator.Set) { s.Members[1].ID = s.Members[0].ID },
		func(s *validator.Set) { s.Members[1].Key = s.Members[0].Key },
		func(s *validator.Set) { s.Anchor = "other" },
		func(s *validator.Set) { s.Members = s.Members[:20] },
	} {
		set := f.set
		set.Members = slices.Clone(set.Members)
		change(&set)
		_, err := NewCommittee(f.point, set, suite.Verifier{})
		reject(t, err)
	}
}

func TestEquivocationOldProofAndHalt(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	for _, phase := range []Phase{Prevote, Precommit} {
		j := f.memory(t)
		pos := Position{1, phase}
		p := f.proof(t, pos, "A")
		must(t, j.Receive(ctx, f.vote(t, 15, pos, "")))
		for _, v := range p[:Quorum-1] {
			must(t, j.Receive(ctx, v))
		}
		must(t, j.Receive(ctx, p[0]))
		if j.Proof(pos, "A") != nil || status(t, j).Decision.Value != "" {
			t.Fatal("duplicate counted")
		}
		must(t, j.Accept(ctx, f.proof(t, Position{4, Prevote}, "")))
		must(t, j.Receive(ctx, p[Quorum-1]))
		j, err := Recover(ctx, f.Committee, j.deps)
		must(t, err)
		must(t, f.VerifyProof(ctx, j.Proof(pos, "A")))
		s := status(t, j)
		if s.Floor.Round != 4 || len(j.Votes(pos)) != 16 {
			t.Fatal(s)
		}
		if phase == Prevote {
			if s.Valid != (Evidence{1, "A"}) || s.Decision.Value != "" {
				t.Fatal(s)
			}
			continue
		}
		if s.Decision != (Evidence{1, "A"}) || s.Installed {
			t.Fatal(s)
		}
		for _, phase := range []Phase{Proposal, Prevote, Precommit} {
			_, err = j.Sign(ctx, Position{4, phase}, "")
			reject(t, err)
		}
		reject(t, j.Install(ctx, "A"))
		reject(t, j.SaveHistory(ctx, "A", []byte("body-B")))
		reject(t, j.SaveHistory(ctx, "B", []byte("body-B")))
		reject(t, j.SaveHistory(ctx, "A", []byte("invalid")))
		reject(t, j.Install(ctx, "A"))
		must(t, j.SaveHistory(ctx, "A", []byte("body-A")))
		reject(t, j.Install(ctx, "B"))
		must(t, j.Install(ctx, "A"))
		err = j.Accept(ctx, f.proof(t, Position{3, Precommit}, "B"))
		if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		j, err = Recover(ctx, f.Committee, j.deps)
		must(t, err)
		s, err = j.Status()
		if !errors.Is(err, ErrConflict) || s.Decision.Value != "A" || s.Conflict.Value != "B" {
			t.Fatal(s, err)
		}
		reject(t, j.Install(ctx, "A"))
	}
}
