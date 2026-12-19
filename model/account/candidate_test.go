package account

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// candidateTx is a registration of member for account name at the next
// nonce, signed by the account only; mutate edits it before the account
// signature, member signs the proof unless nil.
func (c *electionChain) candidateTx(name, member string, signer ed25519.PrivateKey, mutate func(*system.Invocation)) (core.Transaction, error) {
	c.t.Helper()
	raw := registerTx(member, 1_000)
	raw.Nonce, raw.Fee = c.nonce[name]+1, u(1)
	if signer != nil {
		c.prove(name, &raw, signer)
	}
	if mutate != nil {
		v, _ := raw.Native()
		mutate(&v)
		raw.Nonce = v.Nonce
		p, err := v.Encode()
		if err != nil {
			return nil, err
		}
		raw.Payload = &p
	}
	tx, err := sign(c.e, c.keys[name], raw)
	if err != nil {
		return nil, err
	}
	return tx, c.e.ValidateTransaction(context.Background(), tx)
}

// Registration needs the member key's own signature over this chain, shard,
// account, nonce and identity; the account signature alone is not enough.
func TestCandidateProof(t *testing.T) {
	c := electEngine(t, 2, &testElection, "alice", "bob")
	other := electEngine(t, 4, &testElection, "alice")
	reject := func(what string, tx core.Transaction, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: want %q, got %v", what, want, err)
		}
		if tx != nil {
			if _, err := c.e.ExecuteInContext(context.Background(), c.state, []core.Transaction{tx}, c.env); err == nil {
				t.Fatalf("%s: executed", what)
			}
		}
	}
	// Missing: the shape check refuses an empty proof before any signature.
	tx, err := c.candidateTx("alice", "a", nil, nil)
	reject("missing", tx, err, "member key's proof")
	tx, err = c.candidateTx("alice", "a", signerKey("a"), func(r *system.Invocation) {
		r.Args.(*system.CandidatePayload).Candidate.Proof = make([]byte, system.MaxCandidateProof+1)
	})
	reject("oversized", tx, err, "member key's proof")
	// Wrong signer: another key, the account key, or the right key under the
	// account transaction domain.
	tx, err = c.candidateTx("alice", "a", nil, func(r *system.Invocation) {
		r.PublicKey, r.Shard = c.keys["alice"].Public().(ed25519.PublicKey), ShardID(2)
		p, _ := r.CandidatePayload()
		r.Args.(*system.CandidatePayload).Candidate.Proof = ed25519.Sign(signerKey("b"), p)
	})
	reject("other key", tx, err, "invalid member proof")
	tx, err = c.candidateTx("alice", "a", nil, func(r *system.Invocation) {
		r.PublicKey, r.Shard = c.keys["alice"].Public().(ed25519.PublicKey), ShardID(2)
		p, _ := r.CandidatePayload()
		r.Args.(*system.CandidatePayload).Candidate.Proof, _ = gcked.Key(c.keys["alice"]).Sign(context.Background(), system.CandidateDomain(c.e.Chain()), p)
	})
	reject("account key", tx, err, "invalid member proof")
	tx, err = c.candidateTx("alice", "a", nil, func(r *system.Invocation) {
		r.PublicKey, r.Shard = c.keys["alice"].Public().(ed25519.PublicKey), ShardID(2)
		p, _ := r.CandidatePayload()
		r.Args.(*system.CandidatePayload).Candidate.Proof, _ = gcked.Key(signerKey("a")).Sign(context.Background(), Domain(c.e.Chain()), p)
	})
	reject("account domain", tx, err, "invalid member proof")
	// Tampering after the member signed, re-signed by the account.
	for what, m := range map[string]func(*system.Invocation){
		"destination": func(r *system.Invocation) { r.Args.(*system.CandidatePayload).ToShard = ShardID(4) },
		"member ID":   func(r *system.Invocation) { r.Args.(*system.CandidatePayload).Candidate.Member.ID = "node-x" },
		"member key": func(r *system.Invocation) {
			r.Args.(*system.CandidatePayload).Candidate.Member.Key.Bytes = signerKey("b")[32:]
		},
		"nonce":     func(r *system.Invocation) { r.Nonce++ },
		"proof bit": func(r *system.Invocation) { r.Args.(*system.CandidatePayload).Candidate.Proof[0] ^= 1 },
	} {
		tx, err = c.candidateTx("alice", "a", signerKey("a"), m)
		reject(what, tx, err, "invalid member proof")
	}
	// Replay: alice's valid proof under bob's account, on shard 4 (another
	// chain), or on another platform's chain of the same name.
	good := registerTx("a", 1_000)
	good.Nonce, good.Fee = 1, u(1)
	c.prove("alice", &good, signerKey("a"))
	stolen := good
	stolen.PublicKey, stolen.Signature = nil, nil
	tx, err = sign(c.e, c.keys["bob"], stolen)
	if err == nil {
		err = c.e.ValidateTransaction(context.Background(), tx)
	}
	reject("other account", tx, err, "invalid member proof")
	moved := good
	moved.Shard, moved.Signature = ShardID(4), nil
	tx, err = sign(other.e, other.keys["alice"], moved)
	if err == nil {
		err = other.e.ValidateTransaction(context.Background(), tx)
	}
	reject("other shard", nil, err, "invalid member proof")
	foreign := registerTx("a", 1_000)
	foreign.Nonce, foreign.Fee, foreign.Shard = 1, u(1), ShardID(2)
	foreign.PublicKey = c.keys["alice"].Public().(ed25519.PublicKey)
	if err := proveCandidate(&foreign, context.Background(), gcked.Key(signerKey("a")), "chain/another-platform"); err != nil {
		t.Fatal(err)
	}
	tx, err = sign(c.e, c.keys["alice"], foreign)
	if err == nil {
		err = c.e.ValidateTransaction(context.Background(), tx)
	}
	reject("other platform", tx, err, "invalid member proof")
	// SignCandidate refuses a signer that is not the declared member.
	wrong := registerTx("a", 1_000)
	wrong.Nonce, wrong.Shard, wrong.PublicKey = 1, ShardID(2), c.keys["alice"].Public().(ed25519.PublicKey)
	if err := proveCandidate(&wrong, context.Background(), gcked.Key(signerKey("b")), c.e.Chain()); err == nil {
		t.Fatal("signer for another member accepted")
	}
	// The valid registration still executes once; its proof is spent with
	// the nonce.
	tx, err = sign(c.e, c.keys["alice"], good)
	if err != nil {
		t.Fatal(err)
	}
	c.nonce["alice"]++
	c.ok(tx)
	if cs, ok, _ := system.ReadCandidate(context.Background(), c.state, c.addr("alice")); !ok || cs.Member.ID != "node-a" {
		t.Fatalf("not registered: %+v", cs)
	}
	if _, err := c.run(tx); err == nil {
		t.Fatal("replayed registration executed")
	}
	c.conserved()
}

// IDs and keys stay unique while their holder has not fully exited.
func TestCandidateDuplicateIdentity(t *testing.T) {
	c := electEngine(t, 2, &testElection, "alice", "bob")
	c.ok(c.tx("alice", registerTx("a", 1_000)))
	sameID := registerTx("b", 1_000)
	editArgs(&sameID, func(p *system.CandidatePayload) { p.Candidate.Member.ID = "node-a" })
	c.refused(c.txBy("bob", sameID, signerKey("b")), "member ID or key already registered")
	sameKey := registerTx("a", 1_000)
	editArgs(&sameKey, func(p *system.CandidatePayload) { p.Candidate.Member.ID = "node-b" })
	c.refused(c.txBy("bob", sameKey, signerKey("a")), "member ID or key already registered")
	c.refused(c.tx("alice", registerTx("b", 1_000)), "candidate already registered")
	// Resigned, out of every roster, but the bond is not redeemed.
	c.ok(c.tx("alice", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Resign", struct{}{})}))
	c.refused(c.txBy("bob", sameID, signerKey("b")), "vault keeps")
	c.refused(c.tx("alice", registerTx("a", 1_000)), "vault keeps")
	c.ok(c.tx("bob", registerTx("b", 1_000)))
	c.conserved()
}

// A candidate re-registers only after it resigned, left the current and
// locked rosters and every share of its vault, its own and its voters',
// was redeemed. The new candidacy starts from an empty vault.
func TestCandidateReRegisterAfterFullExit(t *testing.T) {
	cfg := system.ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(100), Reward: u(10), AbsencePPM: 100_000}
	c := electEngine(t, 2, &cfg, "a", "b", "v", "d")
	a := c.addr("a")
	reg := func(name, member string) core.Transaction {
		r := registerTx(member, 100)
		return c.tx(name, r)
	}
	c.at(1, []byte("genesis"), reg("a", "a"), c.tx("v", delegateTx(a, 50)))
	c.at(5, nil) // a locked for term 1
	c.at(6, []byte("genesis"), c.tx("a", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Resign", struct{}{})}))
	c.refused(reg("a", "a"), "current or locked roster")
	c.at(10, []byte("node-a")) // a serves term 1 (reward 10)
	c.at(11, nil)              // a misses a slot (10% penalty)
	c.refused(reg("a", "a"), "current or locked roster")
	c.at(12, []byte("genesis"), reg("b", "b"))
	c.at(15, []byte("node-a")) // b locked for term 2; a still serves
	c.refused(reg("a", "a"), "current or locked roster")
	c.at(20, []byte("node-b")) // b takes over; a is out of every roster
	c.refused(reg("a", "a"), "vault keeps")
	bond := c.holding("a", "a").Active
	c.at(21, []byte("node-b"), c.tx("a", unbondTx(a, bond.Units())))
	c.refused(reg("a", "a"), "withdrawal tickets") // and v still votes
	voter := c.holding("a", "v").Active
	c.at(22, []byte("node-b"), c.tx("v", unbondTx(a, voter.Units())))
	c.refused(reg("a", "a"), "withdrawal tickets")
	c.at(31, []byte("node-b"), c.tx("a", redeemTx(a, 1)))
	c.refused(reg("a", "a"), "withdrawal tickets") // v's ticket is open
	c.at(32, []byte("node-b"), c.tx("v", redeemTx(a, 1)))
	if v := c.vault("a"); !v.Total.IsZero() || !v.Balance.IsZero() {
		t.Fatalf("vault not settled: %+v", v)
	}
	// Fully exited: d may now take a's old identity (with its key's consent),
	// and a registers again under a new member.
	c.at(33, []byte("node-b"), reg("d", "a"), reg("a", "a2"))
	cs, _, _ := system.ReadCandidate(context.Background(), c.state, a)
	if cs.Member.ID != "node-a2" || cs.Resigned != 0 || cs.Registered != 33 {
		t.Fatalf("re-registration %+v", cs)
	}
	if got, ok, _ := system.CandidateOf(context.Background(), view.New(c.state), []byte("node-a")); !ok || got != c.addr("d") {
		t.Fatalf("old identity maps to %x %v", got[:4], ok)
	}
	// Nothing inherited: an empty vault at the initial rate, only a's bond,
	// v holds nothing, old tickets stay redeemed.
	v := c.vault("a")
	eq(t, "fresh balance", v.Balance, u(100))
	eq(t, "fresh shares", v.Total.Units(), u(100*assetcap.InitialShareRate))
	if !v.Pending.IsZero() || !c.holding("a", "v").Active.IsZero() {
		t.Fatalf("inherited %+v", c.holding("a", "v"))
	}
	c.refused(c.tx("a", redeemTx(a, 1)), "already redeemed")
	c.refused(c.tx("v", redeemTx(a, 1)), "already redeemed")
	cands, _ := system.ReadCandidates(context.Background(), c.state)
	if len(cands) != 3 {
		t.Fatalf("candidate list %d", len(cands))
	}
	// The renewed candidacy competes, earns and is penalized normally.
	c.at(34, []byte("node-b"), c.tx("v", delegateTx(a, 300)))
	c.at(35, []byte("node-b"))
	s, _ := c.term(4)
	sameNames(t, "term 4", s.Members, "node-a2")
	c.at(40, []byte("node-a2"))
	eq(t, "reward", c.vault("a").Balance, u(410))
	c.at(41, nil)
	eq(t, "penalty", c.vault("a").Balance, u(369))
	c.conserved()
}

// A replay of the same parent and block reproduces a re-registration.
func TestCandidateReRegisterDeterministic(t *testing.T) {
	cfg := system.ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(100)}
	c := electEngine(t, 2, &cfg, "a")
	a := c.addr("a")
	c.at(1, nil, c.tx("a", registerTx("a", 100)), c.tx("a", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Resign", struct{}{})}))
	c.at(2, nil, c.tx("a", unbondTx(a, c.holding("a", "a").Active.Units())))
	c.at(12, nil, c.tx("a", redeemTx(a, 1)))
	tx := c.tx("a", registerTx("a", 100))
	c.env.block.Slot, c.env.height = 13, 13
	first, err := c.e.ExecuteInContext(context.Background(), c.state, []core.Transaction{tx}, c.env)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.e.ExecuteInContext(context.Background(), c.state, []core.Transaction{tx}, c.env)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Writes) != len(second.Writes) || len(first.Receipts) != 1 || mustReceipt(t, first.Receipts[0].Data).Status != StatusSuccess {
		t.Fatalf("re-registration %+v", first.Receipts)
	}
	for k, v := range first.Writes {
		if !bytes.Equal(second.Writes[k], v) {
			t.Fatalf("replay differs at %q", k)
		}
	}
}
