package account

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"maps"
	"strings"
	"testing"

	signcap "github.com/lengzhao/GoChainKit/cap/signer"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
)

var testGovernance = system.GovernanceConfig{MinStake: assetcap.Units(100), FaultSlots: 5, ActivationDelay: 6}

type govChain struct {
	t     *testing.T
	e     *Engine
	env   blockEnv
	state modeltest.Reader
	keys  map[string]ed25519.PrivateKey
	nonce map[string]uint64
}

func staker(name string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("staker/" + name))
	return ed25519.NewKeyFromSeed(seed[:])
}

func addrOf(k ed25519.PrivateKey) assetcap.Address { return Transaction{}.withKey(k).Sender() }

// govEngine is shard id with governance; names get 1,000 each.
func govEngine(t *testing.T, id uint64, g system.GovernanceConfig, names ...string) *govChain {
	t.Helper()
	c := &govChain{t: t, keys: map[string]ed25519.PrivateKey{}, nonce: map[string]uint64{}}
	var alloc []assetcap.Allocation
	for _, n := range names {
		c.keys[n] = staker(n)
		alloc = append(alloc, assetcap.Allocation{Address: addrOf(c.keys[n]), Amount: assetcap.Units(1_000)})
	}
	c.e = bound(t, Config{Network: ShardNetwork(neighborPlatform[:], id), Allocations: alloc, Signatures: gcked.Verifier{},
		Shard: &ShardConfig{Platform: neighborPlatform[:], ID: id, Governance: &g}})
	_, c.env = neighborEngine(t, id, 10, nil)
	c.state = genesisOf(t, c.e)
	return c
}

// tx signs a governance transaction of name with the next nonce.
func (c *govChain) tx(name string, raw Transaction) core.Transaction {
	c.t.Helper()
	c.nonce[name]++
	raw.Nonce, raw.Fee = c.nonce[name], assetcap.Units(1)
	if call, ok := raw.Native(); ok && call.Method == "RegisterCandidate" {
		c.prove(name, &raw, signerKey(strings.TrimPrefix(string(call.Args.(*system.CandidatePayload).Candidate.Member.ID), "node-")))
	}
	return signed(c.t, c.e, c.keys[name], raw)
}

// txBy is tx with the registration proof signed by member instead.
func (c *govChain) txBy(name string, raw Transaction, member ed25519.PrivateKey) core.Transaction {
	c.t.Helper()
	c.nonce[name]++
	raw.Nonce, raw.Fee = c.nonce[name], assetcap.Units(1)
	c.prove(name, &raw, member)
	return signed(c.t, c.e, c.keys[name], raw)
}

// prove has member sign raw's registration for account name on this chain.
func (c *govChain) prove(name string, raw *Transaction, member ed25519.PrivateKey) {
	c.t.Helper()
	raw.PublicKey = c.keys[name].Public().(ed25519.PublicKey)
	raw.Shard = ShardID(c.e.shard.ID)

	if err := proveCandidate(raw, context.Background(), gcked.Key(member), c.e.Chain()); err != nil {
		c.t.Fatal(err)
	}
}

// run executes txs as one block at the current slot, child streak faults;
// on success the state advances and the slot moves on.
func (c *govChain) run(faults uint64, txs ...core.Transaction) ([]core.Receipt, error) {
	c.t.Helper()
	b := *c.env.block
	b.Faults = map[uint64]uint64{2 * c.e.shard.ID: faults, 2*c.e.shard.ID + 1: faults}
	env := c.env
	env.block = &b
	tr, err := c.e.ExecuteInContext(context.Background(), c.state, txs, env)
	if err != nil {
		for _, tx := range txs {
			c.nonce[c.name(tx)]--
		}
		return nil, err
	}
	next := maps.Clone(c.state)
	maps.Copy(next, tr.Writes)
	for _, k := range tr.Deletes {
		delete(next, k)
	}
	c.state = next
	c.env.block.Slot++
	c.env.height++
	return tr.Receipts, nil
}

func (c *govChain) name(tx core.Transaction) string {
	t, _ := Unwrap(tx)
	for n, k := range c.keys {
		if addrOf(k) == t.Sender() {
			return n
		}
	}
	return ""
}

func newSet(tag string, n int) []valcap.Member {
	var out []valcap.Member
	for i := range n {
		k := staker(fmt.Sprintf("%s-%d", tag, i))
		out = append(out, valcap.Member{ID: core.ID(fmt.Sprintf("%s-%d", tag, i)), Key: signcap.PublicKey{Algorithm: "ed25519", Bytes: k[32:]}})
	}
	return out
}

func stake(amount uint64) Transaction {
	return Transaction{Kind: KindCall, Payload: system.Election.MustCall("Stake", system.StakeArgs{Amount: assetcap.Units(amount)})}
}
func unstake(amount uint64) Transaction {
	return Transaction{Kind: KindCall, Payload: system.Election.MustCall("Unstake", system.StakeArgs{Amount: assetcap.Units(amount)})}
}
func vote(child, epoch uint64, ms []valcap.Member) Transaction {
	return Transaction{Kind: KindCall, Payload: system.Election.MustCall("Vote", system.VoteArgs{Child: ShardID(child), Vote: &system.Vote{Epoch: epoch, Members: ms}})}
}

// Stake moves balance into stake within the shard's minimum; unstaking
// returns it and pays only the fee.
func TestStakeAndUnstake(t *testing.T) {
	ctx := context.Background()
	c := govEngine(t, 1, testGovernance, "a")
	if _, err := c.run(0, c.tx("a", stake(99))); !is(err, core.TransactionRejected) {
		t.Fatalf("stake below the root threshold: %v", err)
	}
	if _, err := c.run(0, c.tx("a", stake(400))); err != nil {
		t.Fatal(err)
	}
	s, total, _ := system.ReadStake(ctx, c.state, addrOf(c.keys["a"]))
	a, _ := ReadAccount(ctx, c.state, addrOf(c.keys["a"]))
	if s != assetcap.Units(400) || total != assetcap.Units(400) || a.Balance != assetcap.Units(1_000-401) {
		t.Fatalf("stake %d total %d balance %d", s, total, a.Balance)
	}
	if _, err := c.run(0, c.tx("a", unstake(350))); !is(err, core.TransactionRejected) {
		t.Fatalf("left 50 below the minimum: %v", err)
	}
	if _, err := c.run(0, c.tx("a", unstake(401))); !is(err, core.TransactionRejected) {
		t.Fatalf("unstaked more than staked: %v", err)
	}
	if _, err := c.run(0, c.tx("a", unstake(400))); err != nil {
		t.Fatal(err)
	}
	s, total, _ = system.ReadStake(ctx, c.state, addrOf(c.keys["a"]))
	a, _ = ReadAccount(ctx, c.state, addrOf(c.keys["a"]))
	if s != assetcap.Units(0) || total != assetcap.Units(0) || a.Balance != assetcap.Units(1_000-2) {
		t.Fatalf("after unstake: stake %d total %d balance %d", s, total, a.Balance)
	}
	// Plain chains and shards without governance reject the kinds.
	plain := testEngine(t, "plain", assetcap.Allocation{Address: addrOf(c.keys["a"]), Amount: assetcap.Units(10)})
	if _, err := sign(plain, c.keys["a"], Transaction{Kind: KindCall, Nonce: 1, Payload: system.Election.MustCall("Stake", system.StakeArgs{Amount: assetcap.Units(5)})}); err == nil {
		if err = plain.ValidateTransaction(ctx, signed(t, plain, c.keys["a"], Transaction{Kind: KindCall, Nonce: 1, Payload: system.Election.MustCall("Stake", system.StakeArgs{Amount: assetcap.Units(5)})})); err == nil {
			t.Fatal("plain chain accepted a stake")
		}
	}
}

// Votes need a faulty child, the open epoch and a stake; each staker votes
// once per (child, epoch); more than two thirds of the stake decides and the
// deciding vote emits one KindMembers envelope to the child.
func TestVoteTallyAndDoubleVote(t *testing.T) {
	ctx := context.Background()
	c := govEngine(t, 2, testGovernance, "a", "b", "c", "d")
	if _, err := c.run(0, c.tx("a", stake(400)), c.tx("b", stake(300)), c.tx("c", stake(300))); err != nil {
		t.Fatal(err)
	}
	set, other := newSet("new", 4), newSet("other", 4)
	if _, err := c.run(4, c.tx("a", vote(4, 1, set))); !is(err, core.TransactionRejected) {
		t.Fatalf("vote while the child produces: %v", err)
	}
	if _, err := c.run(5, c.tx("d", vote(4, 1, set))); !is(err, core.TransactionRejected) {
		t.Fatalf("vote without stake: %v", err)
	}
	if _, err := c.run(5, c.tx("a", vote(4, 2, set))); !is(err, core.TransactionRejected) {
		t.Fatalf("vote for a future epoch: %v", err)
	}
	grand := vote(8, 1, set)
	grand.Nonce, grand.Fee = 9, assetcap.Units(1)
	if _, err := sign(c.e, c.keys["a"], grand); err == nil || !strings.Contains(err.Error(), "child") {
		t.Fatal("signed a vote for a grandchild")
	}
	r, err := c.run(5, c.tx("a", vote(4, 1, set)))
	if err != nil {
		t.Fatal(err)
	}
	if len(mustReceipt(t, r[0].Data).Messages) != 0 {
		t.Fatalf("first vote decided: %x", r[0].Data)
	}
	// A second ballot of a for the same epoch, even for another set, fails.
	if _, err := c.run(5, c.tx("a", vote(4, 1, other))); !is(err, core.TransactionRejected) {
		t.Fatalf("double vote: %v", err)
	}
	// b supports another set: 400 and 300 of 1,000 split, nobody decides.
	if r, err = c.run(5, c.tx("b", vote(4, 1, other))); err != nil || len(mustReceipt(t, r[0].Data).Messages) != 0 {
		t.Fatalf("split vote: %v", err)
	}
	slot := c.env.block.Slot
	r, err = c.run(5, c.tx("c", vote(4, 1, set)))
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := ReceiptMessages(r[0].Data, neighborPlatform)
	if err != nil || len(msgs) != 1 {
		t.Fatal(err)
	}
	m, ok := msgs[0], true
	if !ok || err != nil || !isReceiver(m, system.ApplyMembers) || m.Origin != 2 || m.Dst != 4 || m.NextHop != 4 {
		t.Fatalf("deciding vote receipt %v %v %+v", ok, err, m)
	}
	_, input, _ := system.Receiver(m)
	change, _ := shardcap.DecodeMemberChange(input)
	if change.Epoch != 1 || change.Activation != slot+testGovernance.ActivationDelay || shardcap.SetID(change.Members) != shardcap.SetID(set) {
		t.Fatalf("change %+v", change)
	}
	if out, _ := c.e.OutboundEnvelopes(r); len(out) != 1 {
		t.Fatalf("outbound %d", len(out))
	}
	if e, _ := system.IssuedEpoch(ctx, c.state, 4); e != 1 {
		t.Fatalf("issued epoch %d", e)
	}
	// Epoch 1 is closed; the other child's epochs are independent.
	if _, err := c.run(5, c.tx("b", vote(4, 1, set))); !is(err, core.TransactionRejected) {
		t.Fatalf("vote for a closed epoch: %v", err)
	}
	if _, err := c.run(5, c.tx("b", vote(5, 1, set))); err != nil {
		t.Fatalf("vote for shard 5: %v", err)
	}
}

// Stake that voted and moved to another account does not count twice: the
// tally reads every voter's current stake.
func TestVoteMovedStakeCountsOnce(t *testing.T) {
	c := govEngine(t, 2, testGovernance, "a", "b", "c", "d")
	if _, err := c.run(0, c.tx("a", stake(400)), c.tx("b", stake(300)), c.tx("c", stake(300))); err != nil {
		t.Fatal(err)
	}
	set := newSet("new", 4)
	if _, err := c.run(5, c.tx("a", vote(4, 1, set))); err != nil {
		t.Fatal(err)
	}
	// a withdraws, hands its coins to d, d stakes 400 and votes: without
	// recount 800 of 1,000 would pass.
	if _, err := c.run(5, c.tx("a", unstake(400)), c.tx("a", Transaction{Kind: KindTransfer, Payload: &TransferPayload{To: addrOf(c.keys["d"]), Amount: assetcap.Units(500)}})); err != nil {
		t.Fatal(err)
	}
	if _, err := c.run(5, c.tx("d", stake(400))); err != nil {
		t.Fatal(err)
	}
	r, err := c.run(5, c.tx("d", vote(4, 1, set)))
	if err != nil || len(mustReceipt(t, r[0].Data).Messages) != 0 {
		t.Fatalf("moved stake decided: %v", err)
	}
	if e, _ := system.IssuedEpoch(context.Background(), c.state, 4); e != 0 {
		t.Fatalf("issued epoch %d", e)
	}
	r, err = c.run(5, c.tx("b", vote(4, 1, set)))
	if err != nil || len(mustReceipt(t, r[0].Data).Messages) != 1 {
		t.Fatalf("700 of 1,000 should decide: %v", err)
	}
}

func members(origin, dst uint64, tag byte, c shardcap.MemberChange) shardcap.Envelope {
	return shardcap.Envelope{Version: shardcap.EnvelopeVersion, Platform: neighborPlatform, Origin: origin, OriginTx: [32]byte{tag},
		Dst: dst, NextHop: dst, Payload: system.Election.Message(system.ApplyMembers, c.Encode()).Encode()}
}

// A child executes member changes from its parent in any block, empty or
// not, in epoch order only; the change becomes the active set at its
// height, and a replayed or late change has no effect.
func TestChildAppliesMemberChange(t *testing.T) {
	ctx := context.Background()
	e, env := neighborEngine(t, 4, 10, nil)
	state := genesisOf(t, e)
	apply := func(env blockEnv, msgs ...shardcap.Envelope) {
		t.Helper()
		tr, err := e.ExecuteInContext(ctx, state, nil, env.with(msgs...))
		if err != nil {
			t.Fatal(err)
		}
		next := maps.Clone(state)
		maps.Copy(next, tr.Writes)
		state = next
	}
	set1, set2 := newSet("one", 4), newSet("two", 3)
	apply(env, members(2, 4, 1, shardcap.MemberChange{Epoch: 2, Activation: 20, Members: set1})) // skips epoch 1
	apply(env, members(2, 4, 2, shardcap.MemberChange{Epoch: 1, Activation: 10, Members: set1})) // activates in the past
	if g, _ := system.ReadGoverned(ctx, state); g.Pending != nil || g.Members != nil {
		t.Fatalf("ignored changes left state %+v", g)
	}
	apply(env, members(2, 4, 3, shardcap.MemberChange{Epoch: 1, Activation: 16, Members: set1}))
	g, _ := system.ReadGoverned(ctx, state)
	if g.PendingEpoch != 1 || g.PendingHeight != 16 || shardcap.SetID(g.Pending) != shardcap.SetID(set1) {
		t.Fatalf("pending %+v", g)
	}
	if ep, ms := g.At(15); ep != 0 || ms != nil {
		t.Fatal("set switched before its height")
	}
	if ep, ms := g.At(16); ep != 1 || shardcap.SetID(ms) != shardcap.SetID(set1) {
		t.Fatal("set did not switch at its height")
	}
	// A replay of epoch 1 changes nothing.
	apply(env.at(11), members(2, 4, 4, shardcap.MemberChange{Epoch: 1, Activation: 30, Members: set2}))
	if g2, _ := system.ReadGoverned(ctx, state); g2.PendingHeight != 16 {
		t.Fatalf("replay applied: %+v", g2)
	}
	// The block at height 16 (an empty one here) promotes the change.
	b := *env.block
	b.Slot = 16
	apply(blockEnv{height: 16, block: &b})
	g, _ = system.ReadGoverned(ctx, state)
	if g.Pending != nil || g.Epoch != 1 || shardcap.SetID(g.Members) != shardcap.SetID(set1) {
		t.Fatalf("after activation %+v", g)
	}
	// Epoch 2 follows the active epoch.
	b.Slot = 17
	apply(blockEnv{height: 17, block: &b}, members(2, 4, 5, shardcap.MemberChange{Epoch: 2, Activation: 25, Members: set2}))
	if g, _ = system.ReadGoverned(ctx, state); g.PendingEpoch != 2 || g.LastEpoch() != 2 {
		t.Fatalf("epoch 2 %+v", g)
	}
	// Envelopes from anywhere but the parent are invalid.
	bad := members(2, 4, 6, shardcap.MemberChange{Epoch: 3, Activation: 40, Members: set2})
	bad.Origin, bad.Dst, bad.NextHop = 5, 4, 4
	if _, _, err := system.Receiver(bad); err == nil {
		t.Fatal("member change from a sibling validated")
	}
}

// Governance transactions survive the wire encoding pools and blocks use.
func TestGovernanceTransactionEncoding(t *testing.T) {
	c := govEngine(t, 2, testGovernance, "a")
	for _, raw := range []Transaction{stake(150), unstake(50), vote(5, 1, newSet("wire", 16))} {
		tx := c.tx("a", raw)
		data, err := c.e.EncodeTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		back, err := c.e.DecodeTransaction(data)
		if err != nil || back.ID() != tx.ID() {
			t.Fatalf("kind %d round trip: %v", raw.Kind, err)
		}
		if len(data) > MaxTransactionBytes {
			t.Fatalf("kind %d encodes to %d bytes", raw.Kind, len(data))
		}
	}
	// Votes carry no amount; stakes no vote; nothing names a destination.
	bad := []Transaction{
		{Kind: KindCall, Payload: system.Election.MustCall("Vote", map[string]int{"Amount": 1})},
		{Kind: KindCall, Payload: system.Election.MustCall("Stake", map[string]int{"Vote": 1})},
		{Kind: KindCall, Payload: system.Election.MustCall("Stake", map[string]int{"DstShard": 1})},
		{Kind: KindCall, Payload: system.Election.MustCall("Vote", system.VoteArgs{Child: ShardID(4), Vote: &system.Vote{Epoch: 0, Members: newSet("x", 1)}})},
		{Kind: KindCall, Payload: system.Election.MustCall("Vote", system.VoteArgs{Child: ShardID(4), Vote: &system.Vote{Epoch: 1, Members: newSet("x", 17)}})},
		{Kind: KindTransfer, Payload: system.Election.MustCall("Vote", map[string]int{"Vote": 1})},
	}
	for i, raw := range bad {
		raw.Nonce, raw.Fee = 1, assetcap.Units(1)
		if _, err := sign(c.e, c.keys["a"], raw); err == nil {
			t.Fatalf("case %d signed", i)
		}
	}
}

func editArgs[T any](tx *Transaction, edit func(*T)) {
	v, ok := tx.Native()
	if !ok {
		panic("expected native call")
	}
	edit(v.Args.(*T))
	p, err := v.Encode()
	if err != nil {
		panic(err)
	}
	tx.Payload = &p
}
func proveCandidate(tx *Transaction, ctx context.Context, signer signcap.Signer, chain core.ID) error {
	v, ok := tx.Native()
	if !ok {
		return fmt.Errorf("expected candidate call")
	}
	if err := v.SignCandidate(ctx, signer, chain); err != nil {
		return err
	}
	p, err := v.Encode()
	tx.Payload = &p
	return err
}

func isReceiver(m shardcap.Envelope, want string) bool {
	name, _, err := system.Receiver(m)
	return err == nil && name == want
}
