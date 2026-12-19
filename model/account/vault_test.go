package account

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"maps"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"

	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

var testElection = system.ElectionConfig{TermSlots: 100, Seats: 2, MinSelfStake: assetcap.Units(1_000)}

const fund = 1_000_000

// electEngine is shard id with elections; names get fund each.
func electEngine(t *testing.T, id uint64, cfg *system.ElectionConfig, names ...string) *electionChain {
	t.Helper()
	c := &electionChain{t: t, keys: map[string]ed25519.PrivateKey{}, nonce: map[string]uint64{}}
	var alloc []assetcap.Allocation
	for _, n := range names {
		c.keys[n] = staker(n)
		alloc = append(alloc, assetcap.Allocation{Address: addrOf(c.keys[n]), Amount: assetcap.Units(fund)})
	}
	c.e = bound(t, Config{Network: ShardNetwork(neighborPlatform[:], id), Allocations: alloc, Signatures: gcked.Verifier{},
		Shard: &ShardConfig{Platform: neighborPlatform[:], ID: id, Election: cfg}})
	_, c.env = neighborEngine(t, id, 10, nil)
	c.state = genesisOf(t, c.e)
	return c
}

func (c *electionChain) addr(name string) assetcap.Address { return addrOf(c.keys[name]) }

// ok runs txs as one block and fails the test on error.
func (c *electionChain) ok(txs ...core.Transaction) []core.Receipt {
	c.t.Helper()
	r, err := c.run(txs...)
	if err != nil {
		c.t.Fatal(err)
	}
	return r
}

// refused runs tx and expects a rejection mentioning want.
func (c *electionChain) refused(tx core.Transaction, want string) {
	c.t.Helper()
	_, err := c.run(tx)
	if d, ok := disposition(err); !ok || d != core.TransactionRejected || !strings.Contains(err.Error(), want) {
		c.t.Fatalf("want rejection %q, got %v", want, err)
	}
}

// signerKey is the block-signing key of member "node-<name>".
func signerKey(name string) ed25519.PrivateKey { return staker("signer/" + name) }
func memberOf(name string) valcap.Member {
	k := signerKey(name)
	return valcap.Member{ID: core.ID("node-" + name), Key: signcap.PublicKey{Algorithm: KeyAlgorithm, Bytes: k[32:]}}
}
func registerTx(name string, amount uint64) Transaction {
	return Transaction{Kind: KindCall, Payload: system.Election.MustCall("RegisterCandidate", system.CandidatePayload{Candidate: &system.Candidate{Member: memberOf(name)}, Stake: assetcap.Units(amount)})}
}
func delegateTx(to assetcap.Address, amount uint64) Transaction {
	return Transaction{Kind: KindCall, Payload: system.Election.MustCall("Delegate", system.DelegatePayload{Candidate: to, Amount: assetcap.Units(amount)})}
}
func unbondTx(to assetcap.Address, shares assetcap.Amount) Transaction {
	s := assetcap.SharesOf(shares)
	return Transaction{Kind: KindCall, Payload: system.Election.MustCall("Unbond", system.UnbondPayload{Candidate: to, Shares: &s})}
}
func redeemTx(to assetcap.Address, n uint64) Transaction {
	return Transaction{Kind: KindCall, Payload: system.Election.MustCall("Redeem", system.RedeemPayload{Candidate: to, TicketID: n})}
}

func (c *electionChain) vault(name string) system.Vault {
	c.t.Helper()
	v, err := system.ReadVault(context.Background(), c.state, c.addr(name))
	if err != nil {
		c.t.Fatal(err)
	}
	return v
}
func (c *electionChain) holding(cand, owner string) system.Holding {
	c.t.Helper()
	h, err := system.ReadHolding(context.Background(), c.state, c.addr(cand), c.addr(owner))
	if err != nil {
		c.t.Fatal(err)
	}
	return h
}
func (c *electionChain) balance(name string) assetcap.Amount {
	c.t.Helper()
	return c.balanceOf(c.addr(name))
}
func (c *electionChain) balanceOf(a assetcap.Address) assetcap.Amount {
	c.t.Helper()
	b, err := Balance(context.Background(), c.state, a)
	if err != nil {
		c.t.Fatal(err)
	}
	return b
}

func u(v uint64) assetcap.Amount { return assetcap.Units(v) }
func eq[T interface{ Cmp(T) int }](t *testing.T, what string, got, want T) {
	t.Helper()
	if got.Cmp(want) != 0 {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

// conserved checks Σ balances + Σ vault B + burned fees + out − in −
// rewarded + slashed = genesis on one shard.
func (c *electionChain) conserved() {
	c.t.Helper()
	ctx := context.Background()
	var total assetcap.Amount
	for n := range c.keys {
		total, _ = total.Add(c.balance(n))
	}
	vaults, err := system.ReadVaultTotal(ctx, c.state)
	if err != nil {
		c.t.Fatal(err)
	}
	cands, _ := system.ReadCandidates(ctx, c.state)
	var sum assetcap.Amount
	for _, a := range cands {
		v, _ := system.ReadVault(ctx, c.state, a)
		sum, _ = sum.Add(v.Balance)
	}
	eq(c.t, "Σ vault balances", sum, vaults)
	s, _ := ReadSupply(ctx, c.state)
	f, _ := system.ReadElectionFlow(ctx, c.state)
	total, _ = assetcap.Sum(total, vaults, s.Burned, s.Out, f.Slashed)
	total, _ = total.Sub(s.In)
	total, _ = total.Sub(f.Rewarded)
	eq(c.t, "supply", total, u(fund*uint64(len(c.keys))))
}

// The full life of a vault: 1:10,000 first issue, deposits at net value,
// unbonding leaves the vote at once, redemption only after one term.
func TestVaultLifecycle(t *testing.T) {
	c := electEngine(t, 2, &testElection, "alice", "bob")
	alice := c.addr("alice")
	r := c.ok(c.tx("alice", registerTx("alice", 1_000)))
	if mustReceipt(t, r[0].Data).Status != StatusSuccess {
		t.Fatalf("receipt %x", r[0].Data)
	}
	eq(t, "alice shares", c.holding("alice", "alice").Active, assetcap.SharesOf(u(10_000_000)))
	c.ok(c.tx("bob", delegateTx(alice, 500)))
	v := c.vault("alice")
	eq(t, "B", v.Balance, u(1_500))
	eq(t, "T", v.Total, assetcap.SharesOf(u(15_000_000)))
	eq(t, "bob balance", c.balance("bob"), u(fund-501))

	slot := c.env.block.Slot
	r = c.ok(c.tx("bob", unbondTx(alice, u(2_000_000))))
	if n := binary.BigEndian.Uint64(mustReceipt(t, r[0].Data).Output); n != 1 {
		t.Fatalf("ticket %d", n)
	}
	v = c.vault("alice")
	eq(t, "P", v.Pending, assetcap.SharesOf(u(2_000_000)))
	eff, _ := v.Effective()
	eq(t, "effective stake", eff, u(1_300))
	h := c.holding("alice", "bob")
	eq(t, "bob active", h.Active, assetcap.SharesOf(u(3_000_000)))
	if len(h.Tickets) != 1 || h.Tickets[0].Unlock != slot+testElection.TermSlots {
		t.Fatalf("tickets %+v", h.Tickets)
	}
	c.refused(c.tx("bob", unbondTx(alice, u(3_000_001))), "above")
	// Even one slot before the end of a full term the ticket stays locked.
	c.env.block.Slot = slot + testElection.TermSlots - 1
	c.refused(c.tx("bob", redeemTx(alice, 1)), "unlocks at slot")
	c.env.block.Slot = slot + testElection.TermSlots
	r = c.ok(c.tx("bob", redeemTx(alice, 1)))
	y, _ := assetcap.AmountFromBytes(mustReceipt(t, r[0].Data).Output)
	eq(t, "redeemed", y, u(200))
	eq(t, "bob balance", c.balance("bob"), u(fund-503+200))
	c.refused(c.tx("bob", redeemTx(alice, 1)), "already redeemed")
	c.refused(c.tx("bob", redeemTx(alice, 2)), "no withdrawal ticket")
	v = c.vault("alice")
	eq(t, "B", v.Balance, u(1_300))
	eq(t, "P", v.Pending, assetcap.Shares{})
	c.conserved()

	// Resigned candidates take no new deposits; holders still leave.
	c.ok(c.tx("alice", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Resign", struct{}{})}))
	c.refused(c.tx("bob", delegateTx(alice, 1)), "not a standing candidate")
	c.ok(c.tx("bob", unbondTx(alice, u(3_000_000))))
	c.env.block.Slot += testElection.TermSlots
	c.ok(c.tx("bob", redeemTx(alice, 2)))
	c.conserved()
}

// The worked example of validator-election.md §5: rewards and penalties
// touch B only, so a pending withdrawal shares both.
func TestVaultWorkedExample(t *testing.T) {
	c := electEngine(t, 2, &system.ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(70_000)}, "cand", "user")
	cand := c.addr("cand")
	c.ok(c.tx("cand", registerTx("cand", 70_000)))
	c.ok(c.tx("user", delegateTx(cand, 30_000)))
	v := c.vault("cand")
	eq(t, "T", v.Total, assetcap.SharesOf(u(1_000_000_000)))
	c.ok(c.tx("user", unbondTx(cand, u(300_000_000))))
	check := func(step string, b, vEff uint64) {
		t.Helper()
		v := c.vault("cand")
		eq(t, step+" B", v.Balance, u(b))
		e, _ := v.Effective()
		eq(t, step+" V", e, u(vEff))
		eq(t, step+" live stake", c.checkRanking()[0].Stake, u(vEff))
	}
	check("unbond", 100_000, 70_000)
	st := viewStore{view.New(c.state)}
	ctx := context.Background()
	if err := c.e.native.RewardVault(ctx, st, cand, u(10_000)); err != nil {
		t.Fatal(err)
	}
	c.commit(st)
	check("reward", 110_000, 77_000)
	st = viewStore{view.New(c.state)}
	cut, err := c.e.native.SlashVault(ctx, st, cand, assetcap.Ratio{Num: 1, Den: 10})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "cut", cut, u(11_000))
	c.commit(st)
	check("penalty", 99_000, 69_300)
	c.env.block.Slot += 10
	before := c.balance("user")
	c.ok(c.tx("user", redeemTx(cand, 1)))
	got, _ := c.balance("user").Sub(before)
	eq(t, "redeemed + fee", got, u(29_700-1))
	v = c.vault("cand")
	eq(t, "B", v.Balance, u(69_300))
	eq(t, "T", v.Total, assetcap.SharesOf(u(700_000_000)))
	eq(t, "P", v.Pending, assetcap.Shares{})
}

// Edge cases of §6: tiny deposits after a gain, a wiped-out vault, zero-value
// redemptions and the last holder taking the remainder.
func TestVaultBoundaries(t *testing.T) {
	c := electEngine(t, 2, &system.ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(1)}, "cand", "user")
	cand := c.addr("cand")
	c.ok(c.tx("cand", registerTx("cand", 1)))
	c.refused(c.tx("user", registerTx("cand", 1)), "member ID or key already registered")
	c.refused(c.tx("cand", registerTx("other", 1)), "already registered")
	ctx := context.Background()

	// 1 unit = 10,000 shares; a gain of 20,000 makes a share worth 2 units.
	st := viewStore{view.New(c.state)}
	if err := c.e.native.RewardVault(ctx, st, cand, u(20_000)); err != nil {
		t.Fatal(err)
	}
	c.commit(st)
	c.refused(c.tx("user", delegateTx(cand, 1)), "too small")
	c.ok(c.tx("user", delegateTx(cand, 3))) // floor(3·10,000/20,001) = 1 share
	eq(t, "user shares", c.holding("cand", "user").Active, assetcap.SharesOf(u(1)))

	// A redemption worth zero keeps the ticket; shares are never burned for nothing.
	c.ok(c.tx("user", unbondTx(cand, u(1))))
	st = viewStore{view.New(c.state)}
	if _, err := c.e.native.SlashVault(ctx, st, cand, assetcap.Ratio{Num: 1, Den: 1}); err != nil {
		t.Fatal(err)
	}
	c.commit(st)
	c.refused(c.tx("user", delegateTx(cand, 5)), "deposits are paused")
	c.env.block.Slot += 10
	c.refused(c.tx("user", redeemTx(cand, 1)), "worth zero")
	h := c.holding("cand", "user")
	if len(h.Tickets) != 1 || h.Tickets[0].Redeemed {
		t.Fatalf("ticket consumed: %+v", h.Tickets)
	}
	c.conserved()

	// Last-out takes the remainder: floor(T·B/T) = B.
	d := electEngine(t, 2, &system.ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(7)}, "cand", "user")
	cand = d.addr("cand")
	d.ok(d.tx("cand", registerTx("cand", 7)))
	d.ok(d.tx("user", delegateTx(cand, 3)))
	st = viewStore{view.New(d.state)}
	_ = d.e.native.RewardVault(ctx, st, cand, u(1))
	d.commit(st)
	d.ok(d.tx("cand", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Resign", struct{}{})}))
	d.ok(d.tx("user", unbondTx(cand, u(30_000))), d.tx("cand", unbondTx(cand, u(70_000))))
	d.env.block.Slot += 10
	d.ok(d.tx("user", redeemTx(cand, 1)), d.tx("cand", redeemTx(cand, 1)))
	v := d.vault("cand")
	if !v.Balance.IsZero() || !v.Total.IsZero() {
		t.Fatalf("vault not emptied: %+v", v)
	}
	d.conserved()
}

// Extreme amounts: 2^128−1 deposits overflow the 1:10,000 issue and are
// refused before any state changes; Issue never wraps.
func TestVaultOverflow(t *testing.T) {
	_, err := assetcap.Issue(assetcap.MaxAmount, assetcap.Amount{}, assetcap.Shares{})
	if err == nil {
		t.Fatal("max deposit into an empty vault must overflow")
	}
	limit, _ := assetcap.MaxAmount.Div(u(assetcap.InitialShareRate))
	v := system.Vault{}
	if _, err := v.Deposit(limit); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Deposit(u(1)); err == nil {
		t.Fatal("total shares beyond 2^128−1 accepted")
	}
	if eff, err := v.Effective(); err != nil || eff.Cmp(limit) != 0 {
		t.Fatalf("effective %v %v", eff, err)
	}
}

// Malformed vault transactions fail before execution.
func TestVaultShape(t *testing.T) {
	c := electEngine(t, 2, &testElection, "alice")
	zero := assetcap.Shares{}
	for name, raw := range map[string]Transaction{
		"register to":      {Kind: KindCall, Payload: system.Election.MustCall("RegisterCandidate", map[string]int{"To": 1})},
		"register no body": {Kind: KindCall, Payload: system.Election.MustCall("RegisterCandidate", system.CandidatePayload{Stake: u(100)})},
		"delegate no to":   {Kind: KindCall, Payload: system.Election.MustCall("Delegate", system.DelegatePayload{Amount: u(1)})},
		"unbond zero":      {Kind: KindCall, Payload: system.Election.MustCall("Unbond", system.UnbondPayload{Candidate: c.addr("alice"), Shares: &zero})},
		"unbond amount":    {Kind: KindCall, Payload: system.Election.MustCall("Unbond", map[string]int{"Amount": 1})},
		"redeem no ticket": {Kind: KindCall, Payload: system.Election.MustCall("Redeem", system.RedeemPayload{Candidate: c.addr("alice")})},
		"shares on xfer":   {Kind: KindTransfer, Payload: system.Election.MustCall("Unbond", map[string]int{"Shares": 1})},
		"resign amount":    {Kind: KindCall, Payload: system.Election.MustCall("Resign", map[string]int{"Amount": 1})},
		"unbond cross":     {Kind: KindCall, Payload: system.Election.MustCall("Unbond", map[string]int{"DstShard": 1})},
	} {
		raw.Nonce = 1
		if _, err := sign(c.e, c.keys["alice"], raw); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	plain := electEngine(t, 2, nil, "alice")
	if _, err := plain.run(plain.tx("alice", registerTx("alice", 100))); err == nil {
		t.Fatal("vault transaction accepted without elections")
	}
}

// A neighbor's vote moves real principal: the source debits it into an
// envelope; the target mints shares even in an empty block, credits the
// voter on failure and consumes each message once.
func TestCrossShardVote(t *testing.T) {
	ctx := context.Background()
	src := electEngine(t, 4, nil, "voter")
	dst := electEngine(t, 2, &testElection, "cand")
	cand := dst.addr("cand")
	dst.ok(dst.tx("cand", registerTx("cand", 1_000)))

	raw := delegateTx(cand, 600)
	editArgs(&raw, func(p *system.DelegatePayload) { p.ToShard = ShardID(2) })
	r := src.ok(src.tx("voter", raw))
	ms, err := src.e.OutboundEnvelopes(r)
	if err != nil || len(ms) != 1 || !isReceiver(ms[0], system.ReceiveStake) || ms[0].Dst != 2 {
		t.Fatalf("envelopes %+v %v", ms, err)
	}
	eq(t, "voter on source", src.balance("voter"), u(fund-601))
	s, _ := ReadSupply(ctx, src.state)
	eq(t, "source out", s.Out, u(600))

	// A second vote for a candidate that does not exist.
	raw = delegateTx(assetcap.Address{9}, 50)
	editArgs(&raw, func(p *system.DelegatePayload) { p.ToShard = ShardID(2) })
	r = src.ok(src.tx("voter", raw))
	bad, _ := src.e.OutboundEnvelopes(r)

	// Empty target block: credits only.
	dst.env = dst.env.with(ms[0], bad[0])
	dst.ok()
	voter := src.addr("voter")
	h, err := system.ReadHolding(ctx, dst.state, cand, voter)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "inbound live stake", dst.checkRanking()[0].Stake, u(1600))
	eq(t, "voter shares", h.Active, assetcap.SharesOf(u(6_000_000)))
	res, ok, err := system.ReadStakeResult(ctx, dst.state, ms[0].ID())
	if err != nil || !ok || res.Status != system.StakeMinted {
		t.Fatalf("result %+v %v %v", res, ok, err)
	}
	res, ok, _ = system.ReadStakeResult(ctx, dst.state, bad[0].ID())
	if !ok || res.Status != system.StakeCredited || res.Reason == "" {
		t.Fatalf("failed vote result %+v", res)
	}
	eq(t, "voter balance on target", dst.balanceOf(voter), u(50))
	s, _ = ReadSupply(ctx, dst.state)
	eq(t, "target in", s.In, u(650))
	vt, _ := system.ReadVaultTotal(ctx, dst.state)
	eq(t, "vault total", vt, u(1_600))

	// Replaying a consumed message invalidates the block.
	dst.env = dst.env.with(ms[0])
	if _, err := dst.run(); err == nil || !strings.Contains(err.Error(), "already consumed") {
		t.Fatalf("replay: %v", err)
	}

	// Platform conservation: both shards' balances, vaults, fees and flows.
	var total assetcap.Amount
	for _, c := range []*electionChain{src, dst} {
		s, _ := ReadSupply(ctx, c.state)
		vt, _ := system.ReadVaultTotal(ctx, c.state)
		total, _ = assetcap.Sum(total, vt, s.Burned, s.Out)
		total, _ = total.Sub(s.In)
	}
	total, _ = assetcap.Sum(total, src.balance("voter"), dst.balance("cand"), dst.balanceOf(voter))
	eq(t, "platform supply", total, u(2*fund))
}

// A vote whose destination is not a neighbor is refused at the source.
func TestCrossShardVoteNeighborsOnly(t *testing.T) {
	src := electEngine(t, 4, nil, "voter")
	raw := delegateTx(assetcap.Address{1}, 5)
	editArgs(&raw, func(p *system.DelegatePayload) { p.ToShard = ShardID(3) })
	src.refused(src.tx("voter", raw), "not a neighbor")
}

func (c *electionChain) commit(st viewStore) {
	w, _ := st.View.Changes()
	next := maps.Clone(c.state)
	maps.Copy(next, w)
	c.state = next
}

// The pool refuses vault transactions that would fail at the next block.
func TestVaultAdmission(t *testing.T) {
	c := electEngine(t, 2, &testElection, "alice", "bob")
	alice := c.addr("alice")
	c.ok(c.tx("alice", registerTx("alice", 1_000)))
	c.ok(c.tx("alice", delegateTx(alice, 1)))
	c.ok(c.tx("alice", unbondTx(alice, u(1_000))))
	ctx := context.Background()
	early := c.tx("alice", redeemTx(alice, 1))
	if _, err := c.e.CheckAdmission(ctx, c.state, early, c.env); err == nil || !strings.Contains(err.Error(), "unlocks at slot") {
		t.Fatalf("early redemption admitted: %v", err)
	}
	c.nonce["alice"]--
	ok := c.tx("bob", delegateTx(alice, 5))
	if _, err := c.e.CheckAdmission(ctx, c.state, ok, c.env); err != nil {
		t.Fatal(err)
	}
	// A later nonce waits for its predecessor instead of being judged now.
	c.nonce["bob"]++
	later := c.tx("bob", unbondTx(alice, u(1)))
	if a, err := c.e.CheckAdmission(ctx, c.state, later, c.env); err != nil || !a.Deferred {
		t.Fatalf("later nonce: %+v %v", a, err)
	}
}

func TestFixedRegistrationBondAndFreeVotes(t *testing.T) {
	c := electEngine(t, 2, &testElection, "a", "b")
	a := c.addr("a")
	c.refused(c.tx("a", registerTx("a", 999)), "must equal")
	c.refused(c.tx("a", registerTx("a", 1001)), "must equal")
	c.ok(c.tx("a", registerTx("a", 1000)))
	c.ok(c.tx("b", delegateTx(a, 5000)), c.tx("a", delegateTx(a, 200)))
	c.refused(c.tx("a", unbondTx(a, u(2000001))), "retain registration bond")
	c.ok(c.tx("a", unbondTx(a, u(2000000))), c.tx("b", unbondTx(a, u(50000000))))
	c.refused(c.tx("a", unbondTx(a, u(1))), "retain registration bond")
	eq(t, "locked shares", c.holding("a", "a").Active, assetcap.SharesOf(u(10000000)))
	c.conserved()
}

// Registration is paid on the source. All outcomes, including rejected
// deposits, settle on the target without a return message.
func TestNeighborRegistrationSettlement(t *testing.T) {
	src := electEngine(t, 4, nil, "alice", "bob")
	dst := electEngine(t, 2, &testElection, "alice", "bob")
	send := func(owner, member string, bond uint64) shardcap.Envelope {
		t.Helper()
		raw := registerTx(member, bond)
		editArgs(&raw, func(p *system.CandidatePayload) { p.ToShard = ShardID(2) })
		receipts := src.ok(src.tx(owner, raw))
		ms, err := src.e.OutboundEnvelopes(receipts)
		if err != nil || len(ms) != 1 || ms[0].Dst != 2 || !isReceiver(ms[0], system.ReceiveCandidate) {
			t.Fatalf("registration messages: %+v, %v", ms, err)
		}
		return ms[0]
	}
	for _, tc := range []struct {
		owner, member string
		bond          uint64
		status        string
	}{
		{"alice", "one", 1000, system.StakeMinted},
		{"alice", "two", 1000, system.StakeCredited},
		{"bob", "one", 1000, system.StakeCredited},
		{"bob", "two", 999, system.StakeCredited},
		{"bob", "two", 1000, system.StakeMinted},
	} {
		m := send(tc.owner, tc.member, tc.bond)
		dst.env = dst.env.with(m)
		dst.ok()
		result, ok, err := system.ReadStakeResult(t.Context(), dst.state, m.ID())
		if err != nil || !ok || result.Status != tc.status || result.Voter != src.addr(tc.owner) || result.Candidate != result.Voter || result.Amount != u(tc.bond) {
			t.Fatalf("%+v: %+v %v", tc, result, err)
		}
		src.conserved()
		dst.conserved()
		if _, err := dst.run(); err == nil || !strings.Contains(err.Error(), "already consumed") {
			t.Fatalf("replay: %v", err)
		}
	}
	eq(t, "alice principal", dst.balance("alice"), u(fund+1000))
	eq(t, "bob principal", dst.balance("bob"), u(fund+1999))
	eq(t, "alice vault", dst.vault("alice").Balance, u(1000))
	eq(t, "bob vault", dst.vault("bob").Balance, u(1000))
	if got := len(dst.checkRanking()); got != 2 {
		t.Fatalf("ranked %d", got)
	}
	raw := registerTx("other", 1000)
	editArgs(&raw, func(p *system.CandidatePayload) { p.ToShard = ShardID(1) })
	src.refused(src.tx("alice", raw), "not a neighbor")
}
