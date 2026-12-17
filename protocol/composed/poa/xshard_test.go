package poa

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	cmodel "github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// The platform test runs two shards of a three-shard platform as in-process
// PoA clusters with finality (shard 2 exists only in the manifest, so its
// identity can be impersonated). Every slot both shards advance; relays are
// explicit calls so delay, duplication and reordering are controlled.

const (
	xsShards  = 3
	xsGenesis = uint64(1_000_000)
)

type user struct {
	key   ed25519.PrivateKey
	addr  assetcap.Address
	home  uint64
	nonce uint64
}

type platform struct {
	t        *testing.T
	ctx      context.Context
	id       []byte
	shards   []*cluster // shards[0], shards[1] run; index = shard ID
	verifier *SourceVerifier
	users    map[string]*user
	genesis  map[uint64]uint64
}

// xsUser is a key funded on shard home; accounts are per chain, so home is
// only where this test gives it a balance.
func xsUser(home uint64, tag byte) *user {
	seed := sha256.Sum256([]byte{tag})
	key := ed25519.NewKeyFromSeed(seed[:])
	return &user{key: key, addr: asset.AddressOf(key.Public().(ed25519.PublicKey)), home: home}
}

func newPlatform(t *testing.T, n int) *platform {
	id := sha256.Sum256([]byte("xshard test platform"))
	p := &platform{t: t, ctx: context.Background(), id: id[:], users: map[string]*user{}, genesis: map[uint64]uint64{}}
	p.users["alice"] = xsUser(0, 'a') // shard 0
	p.users["carol"] = xsUser(0, 'c') // shard 0
	p.users["bob"] = xsUser(1, 'b')   // shard 1
	p.users["dave"] = xsUser(1, 'd')  // shard 1
	alloc := map[uint64][]assetcap.Allocation{
		0: {{Address: p.users["alice"].addr, Amount: assetcap.Units(xsGenesis)}, {Address: p.users["carol"].addr, Amount: assetcap.Units(xsGenesis)}},
		1: {{Address: p.users["bob"].addr, Amount: assetcap.Units(xsGenesis)}},
	}
	// The verifier is a dependency of every shard's model but its
	// configuration needs every shard's binding; bindings do not depend on the
	// verifier, so derive them first with a placeholder.
	lazy := &lazyVerifier{}
	var specs []*cluster
	var sources []SourceShard
	for s := range uint64(xsShards) {
		c := newClusterSpec(t, n, byte(s+1))
		c.network = account.ShardNetwork(p.id, s+1)
		cfg := account.Config{Network: c.network, Signatures: suite.Verifier{}, Allocations: alloc[s], Shard: &account.ShardConfig{Platform: p.id, ID: s + 1}, Verifier: lazy}
		c.model = func() (cmodel.Engine, error) { return account.New(cfg) }
		engine, e := c.model()
		if e != nil {
			t.Fatal(e)
		}
		members, _ := NewMembers(MembersConfig{Members: c.members})
		rule, _ := New(Config{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot}, Deps{Members: members, Verifier: &suite.Verifier{}})
		choice, _ := NewChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: &suite.Verifier{}})
		proto, e := composed.New(composed.Config{Network: c.network, GenesisTime: clusterGenesis, StateCommitment: "state-tree/v1"}, engine, rule, choice)
		if e != nil {
			t.Fatal(e)
		}
		g, _, _ := proto.Genesis(p.ctx)
		gv, _ := composed.Unwrap(g)
		sources = append(sources, SourceShard{Shard: s + 1, Binding: gv.Header.Binding, Members: c.members})
		specs = append(specs, c)
		for _, a := range alloc[s] {
			p.genesis[s] += u64(a.Amount)
		}
	}
	v, e := NewSourceVerifier(SourceVerifierConfig{Shards: sources}, SourceVerifierDeps{Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	lazy.v, p.verifier = v, v
	p.shards = specs[:2]
	for _, c := range p.shards {
		c.boot()
	}
	t.Cleanup(func() {
		for _, c := range p.shards {
			c.close()
		}
	})
	return p
}

type lazyVerifier struct{ v *SourceVerifier }

func (l *lazyVerifier) VerifySource(ctx context.Context, src uint64, proof []byte) (shardcap.Source, error) {
	if l.v == nil {
		return shardcap.Source{}, errors.New("verifier not configured")
	}
	return l.v.VerifySource(ctx, src, proof)
}

func (p *platform) steps(k int) {
	for range k {
		for _, c := range p.shards {
			c.step()
		}
	}
}

// node returns the first online member of shard s.
// chain is shard s's genesis binding, the signing domain of its transactions.
func (p *platform) chain(s uint64) core.ID {
	return p.shards[s].nodes[0].p.ExecutionModel().(*account.Engine).Chain()
}

func (p *platform) node(s uint64) *clusterNode {
	for _, n := range p.shards[s].nodes {
		if n.online {
			return n
		}
	}
	p.t.Fatalf("shard %d has no online member", s)
	return nil
}

func (p *platform) state(s uint64, final bool) core.StateReader {
	c, n := p.shards[s], p.node(s)
	id, e := n.store.Head(p.ctx)
	if e != nil {
		p.t.Fatal(e)
	}
	if final {
		f, e := HeaderFinality(c.block(n, id))
		if e != nil {
			p.t.Fatal(e)
		}
		id = core.ID(string(f.Finalized.ID))
	}
	r, e := n.store.Snapshot(p.ctx, id)
	if e != nil {
		p.t.Fatal(e)
	}
	p.t.Cleanup(func() { r.Close() })
	return r
}

func (p *platform) balance(name string) uint64 {
	u := p.users[name]
	b, e := account.Balance(p.ctx, p.state(u.home, false), u.addr)
	if e != nil {
		p.t.Fatal(e)
	}
	return u64(b)
}

// xtransfer signs a cross-shard transfer and gossips it on the sender's shard.
func (p *platform) xtransfer(from, to string, amount, fee uint64) core.Transaction {
	u, v := p.users[from], p.users[to]
	u.nonce++
	raw := account.Transaction{Kind: account.KindXTransfer, Shard: account.ShardID(u.home + 1), DstShard: account.ShardID(v.home + 1), Nonce: u.nonce, To: v.addr, Amount: assetcap.Units(amount), Fee: assetcap.Units(fee)}
	if e := raw.Sign(p.ctx, suite.Key(u.key), p.chain(u.home)); e != nil {
		p.t.Fatal(e)
	}
	tx, e := account.Wrap(raw, p.chain(u.home))
	if e != nil {
		p.t.Fatal(e)
	}
	c := p.shards[u.home]
	c.pool = append(c.pool, tx)
	return tx
}

// claims runs a relay from src to dst: it reads the destination inbox and
// the source's finalized outbox and returns the claim transactions.
func (p *platform) claims(src, dst uint64) []core.Transaction {
	next, e := account.NextInbound(p.ctx, p.state(dst, false), src+1)
	if e != nil {
		p.t.Fatal(e)
	}
	n := p.node(src)
	cs, e := Outbound(p.ctx, n.p, n.store, dst+1, next, 64)
	if e != nil {
		p.t.Fatal(e)
	}
	var out []core.Transaction
	for _, c := range cs {
		tx, e := account.ClaimTransaction(p.chain(dst), c)
		if e != nil {
			p.t.Fatal(e)
		}
		out = append(out, tx)
	}
	return out
}

func (p *platform) submit(dst uint64, txs ...core.Transaction) {
	p.shards[dst].pool = append(p.shards[dst].pool, txs...)
}

func (p *platform) relay(src, dst uint64) int {
	txs := p.claims(src, dst)
	p.submit(dst, txs...)
	return len(txs)
}

func (p *platform) status(src, dst uint64, seq uint64) shardcap.Status {
	s, e := account.MessageStatus(p.ctx, src+1, dst+1, seq, p.state(src, false), p.state(src, true), p.state(dst, false), p.state(dst, true))
	if e != nil {
		p.t.Fatal(e)
	}
	return s
}

// conserve checks, per running shard and for both head and finalized state,
// Σ balances + burned + out − in = genesis, and that the destination never
// credits more than the source emitted (no double crediting).
func (p *platform) conserve() {
	t := p.t
	supplies := map[uint64]account.Supply{}
	for s := range uint64(len(p.shards)) {
		for _, final := range []bool{false, true} {
			st := p.state(s, final)
			var sum uint64
			e := st.Scan(p.ctx, []byte("model/account/address/"), func(_, v []byte) error {
				b, _ := assetcap.AmountFromBytes(v[:assetcap.AmountSize])
				sum += u64(b)
				return nil
			})
			if e != nil {
				t.Fatal(e)
			}
			sup, e := account.ReadSupply(p.ctx, st)
			if e != nil {
				t.Fatal(e)
			}
			if sum+u64(sup.Burned)+u64(sup.Out)-u64(sup.In) != p.genesis[s] {
				t.Fatalf("shard %d (final=%v) supply broken: balances %d burned %d out %d in %d genesis %d", s, final, sum, sup.Burned, sup.Out, sup.In, p.genesis[s])
			}
			if !final {
				supplies[s] = sup
			}
		}
	}
	// Only 0→1 and 1→0 flows exist among running shards.
	if supplies[0].Out.Less(supplies[1].In) || supplies[1].Out.Less(supplies[0].In) {
		t.Fatalf("credited more than emitted: %+v", supplies)
	}
}

// waitStatus steps until message (src→dst, seq) reaches want.
func (p *platform) waitStatus(src, dst uint64, seq uint64, want shardcap.Status, max int) {
	for i := 0; i < max; i++ {
		if p.status(src, dst, seq) == want {
			return
		}
		p.steps(1)
	}
	p.t.Fatalf("message %d→%d #%d: status %s, want %s", src, dst, seq, p.status(src, dst, seq), want)
}

func xsMembers() int {
	if raceEnabled || testing.Short() {
		return 4
	}
	return 7
}

// T-XS-1, 未确认, 延迟, 重启 (T-XS-4): the normal path with status at every
// stage, plus restart of the destination before the claim is final.
func TestCrossShardTransferLifecycle(t *testing.T) {
	p := newPlatform(t, xsMembers())
	p.steps(3)
	p.xtransfer("alice", "bob", 1000, 7)
	p.steps(1)
	if got := p.status(0, 1, 1); got != shardcap.StatusSent {
		t.Fatalf("after inclusion: %s", got)
	}
	// Unconfirmed: the source block is included but not final, so no relay
	// can build a claim yet and nothing is credited.
	if n := len(p.claims(0, 1)); n != 0 {
		t.Fatalf("relay produced %d claims for an unfinalized message", n)
	}
	if p.balance("alice") != xsGenesis-1007 || p.balance("bob") != xsGenesis {
		t.Fatal("unexpected balances before finality", p.balance("alice"), p.balance("bob"))
	}
	p.conserve()
	p.waitStatus(0, 1, 1, shardcap.StatusFinalized, 6)
	if n := p.relay(0, 1); n != 1 {
		t.Fatalf("relay produced %d claims", n)
	}
	p.waitStatus(0, 1, 1, shardcap.StatusIncluded, 3)
	if p.balance("bob") != xsGenesis+1000 {
		t.Fatal("bob not credited", p.balance("bob"))
	}
	p.conserve()
	// T-XS-4: every destination member crashes while the claim is included
	// but not final, then restarts from disk.
	if p.status(0, 1, 1) == shardcap.StatusDelivered {
		t.Fatal("claim finalized too early to test restart")
	}
	for _, n := range p.shards[1].nodes {
		p.shards[1].crash(n)
	}
	for _, n := range p.shards[1].nodes {
		p.shards[1].start(n)
	}
	if p.balance("bob") != xsGenesis+1000 || p.status(0, 1, 1) != shardcap.StatusIncluded {
		t.Fatal("destination state changed across restart")
	}
	// The relay sees the message as consumed and stays quiet.
	if n := len(p.claims(0, 1)); n != 0 {
		t.Fatalf("relay re-claimed %d delivered messages", n)
	}
	p.waitStatus(0, 1, 1, shardcap.StatusDelivered, 6)
	if p.balance("bob") != xsGenesis+1000 {
		t.Fatal("double credit", p.balance("bob"))
	}
	// And back again 1→0.
	p.xtransfer("bob", "carol", 400, 1)
	p.waitStatus(1, 0, 1, shardcap.StatusFinalized, 8)
	p.relay(1, 0)
	p.waitStatus(1, 0, 1, shardcap.StatusDelivered, 8)
	if p.balance("carol") != xsGenesis+400 || p.balance("bob") != xsGenesis+1000-401 {
		t.Fatal("reverse transfer", p.balance("carol"), p.balance("bob"))
	}
	p.conserve()
}

// 重复 / T-RP-3 / T-XS-3: the same claim in one block, in a later block, after
// a restart, and overlapping claims from competing relays credit once.
func TestCrossShardDuplicateClaims(t *testing.T) {
	p := newPlatform(t, xsMembers())
	p.steps(2)
	p.xtransfer("alice", "bob", 10, 0)
	p.xtransfer("alice", "dave", 20, 0) // same block: seq 1 and 2
	p.waitStatus(0, 1, 2, shardcap.StatusFinalized, 8)
	full := p.claims(0, 1)
	if len(full) != 1 || len(mustClaim(t, full[0]).Messages) != 2 {
		t.Fatalf("want one claim with two messages, got %d", len(full))
	}
	// A competing relay claims only seq 1 (a different transaction ID).
	partial := subClaim(t, p, full[0], 1)
	if partial.ID() == full[0].ID() {
		t.Fatal("expected distinct claim transactions")
	}
	p.submit(1, full[0], full[0], partial)
	p.steps(1)
	if p.balance("bob") != xsGenesis+10 || p.balance("dave") != 20 {
		t.Fatal("duplicate credit in one round", p.balance("bob"), p.balance("dave"))
	}
	// Resubmission in a later block is rejected at admission and execution.
	engine := p.node(1).p.ExecutionModel().(*account.Engine)
	for _, tx := range []core.Transaction{full[0], partial} {
		if _, e := engine.CheckAdmission(p.ctx, p.state(1, false), tx, nil); !isRejected(e) {
			t.Fatalf("resubmitted claim admitted: %v", e)
		}
	}
	p.submit(1, full[0], partial)
	p.steps(2)
	// After a restart of every destination member.
	for _, n := range p.shards[1].nodes {
		p.shards[1].crash(n)
		p.shards[1].start(n)
	}
	p.submit(1, full[0], partial)
	p.steps(3)
	if p.balance("bob") != xsGenesis+10 || p.balance("dave") != 20 || len(p.shards[1].pool) != 0 {
		t.Fatal("duplicate credit", p.balance("bob"), p.balance("dave"), len(p.shards[1].pool))
	}
	sup, _ := account.ReadSupply(p.ctx, p.state(1, false))
	if sup.In != assetcap.Units(30) {
		t.Fatal("inbound total", sup.In)
	}
	// A block that includes a consumed claim is invalid as a whole.
	if _, e := engine.Execute(p.ctx, p.state(1, false), []core.Transaction{full[0]}); !isRejected(e) {
		t.Fatalf("block with consumed claim executed: %v", e)
	}
	p.conserve()
}

// 乱序 / 延迟 / T-RP-4 / T-XS-2: relays offline while messages accumulate
// over several blocks; later claims arrive first and wait for the gap.
func TestCrossShardOutOfOrderAndDelayedRelay(t *testing.T) {
	p := newPlatform(t, xsMembers())
	p.steps(2)
	for i := range 3 { // three blocks, one message each
		p.xtransfer("alice", "bob", uint64(100+i), 1)
		p.steps(1)
	}
	p.xtransfer("carol", "dave", 5, 0)
	p.xtransfer("alice", "dave", 6, 0)
	p.steps(10) // relay offline: everything final, nothing delivered
	if p.balance("bob") != xsGenesis || p.status(0, 1, 5) != shardcap.StatusFinalized {
		t.Fatal("delivered without relay")
	}
	claims := p.claims(0, 1)
	if len(claims) != 4 {
		t.Fatalf("want 4 claims (one per source block), got %d", len(claims))
	}
	// Deliver in reverse: everything after seq 1 waits in the pool.
	engine := p.node(1).p.ExecutionModel().(*account.Engine)
	adm, e := engine.CheckAdmission(p.ctx, p.state(1, false), claims[3], nil)
	if e != nil || !adm.Deferred || adm.Gap != 3 {
		t.Fatalf("out-of-order admission %+v %v", adm, e)
	}
	p.submit(1, claims[3], claims[2], claims[1])
	p.steps(3)
	if p.balance("bob") != xsGenesis || p.status(0, 1, 2) != shardcap.StatusFinalized || len(p.shards[1].pool) != 3 {
		t.Fatal("out-of-order claims were credited")
	}
	p.submit(1, claims[0])
	p.waitStatus(0, 1, 5, shardcap.StatusDelivered, 10)
	if p.balance("bob") != xsGenesis+100+101+102 || p.balance("dave") != 11 {
		t.Fatal("balances", p.balance("bob"), p.balance("dave"))
	}
	if n := len(p.claims(0, 1)); n != 0 {
		t.Fatalf("relay found %d undelivered claims", n)
	}
	p.conserve()
}

// 未确认 with a finality stall: a message included while the source cannot
// finalize is not claimable; after recovery the proof spans the stall.
func TestCrossShardAcrossFinalityStall(t *testing.T) {
	p := newPlatform(t, xsMembers())
	p.steps(3)
	src := p.shards[0]
	f := (len(src.nodes) - 1) / 3
	// f+1 offline: no quorum, so neither finality nor timeout certificates.
	// They are the proposers from height H+3 on, so H+1 (with the transfer)
	// and H+2 are still produced before the chain waits for them.
	n := len(src.nodes)
	head := src.head(src.nodes[0]).Header.Height
	var down []*clusterNode
	for i := range f + 1 {
		down = append(down, src.nodes[(int(head)+2+i)%n])
	}
	for _, n := range down {
		src.crash(n)
	}
	p.xtransfer("alice", "bob", 77, 0)
	p.steps(8)
	if got := p.status(0, 1, 1); got != shardcap.StatusSent {
		t.Fatalf("status during stall: %s", got)
	}
	if n := len(p.claims(0, 1)); n != 0 {
		t.Fatal("claim built during stall")
	}
	for _, n := range down {
		src.start(n)
	}
	p.waitStatus(0, 1, 1, shardcap.StatusFinalized, 12)
	claims := p.claims(0, 1)
	var proof SourceProof
	if e := json.Unmarshal(mustClaim(t, claims[0]).Proof, &proof); e != nil {
		t.Fatal(e)
	}
	if len(proof.Headers) < 2 {
		t.Fatalf("expected a header chain across the stall, got %d", len(proof.Headers))
	}
	p.submit(1, claims...)
	p.waitStatus(0, 1, 1, shardcap.StatusDelivered, 8)
	if p.balance("bob") != xsGenesis+77 {
		t.Fatal(p.balance("bob"))
	}
	p.conserve()
}

// 伪造 / T-RP-5 / T-RP-7 / T-WS-6: tampered messages, impersonated sources,
// forged and foreign certificates and misrouted claims are rejected both at
// admission and inside block execution; nothing is credited.
func TestCrossShardForgedClaims(t *testing.T) {
	p := newPlatform(t, xsMembers())
	p.steps(2)
	p.xtransfer("alice", "bob", 50, 0)
	p.xtransfer("bob", "carol", 60, 0)
	p.waitStatus(0, 1, 1, shardcap.StatusFinalized, 8)
	p.waitStatus(1, 0, 1, shardcap.StatusFinalized, 8)
	good := mustClaim(t, p.claims(0, 1)[0])
	reverse := mustClaim(t, p.claims(1, 0)[0])
	dst := p.chain(1)

	edit := func(f func(c *shardcap.Claim)) shardcap.Claim {
		var c shardcap.Claim
		raw, _ := json.Marshal(good)
		_ = json.Unmarshal(raw, &c)
		f(&c)
		return c
	}
	editProof := func(f func(sp *SourceProof)) func(c *shardcap.Claim) {
		return func(c *shardcap.Claim) {
			var sp SourceProof
			if e := json.Unmarshal(c.Proof, &sp); e != nil {
				t.Fatal(e)
			}
			f(&sp)
			c.Proof, _ = json.Marshal(sp)
		}
	}
	forgedKey := ed25519.NewKeyFromSeed(make([]byte, 32))
	cases := map[string]shardcap.Claim{
		"amount":    edit(func(c *shardcap.Claim) { c.Messages[0].Amount = assetcap.Units(5000) }),
		"recipient": edit(func(c *shardcap.Claim) { c.Messages[0].To = p.users["dave"].addr }),
		"sequence":  edit(func(c *shardcap.Claim) { c.Messages[0].Seq = 2 }),
		"source-2":  edit(func(c *shardcap.Claim) { c.Messages[0].Src = 3 }),
		// Rewrite the source header to commit a forged message instead.
		"outbox": edit(func(c *shardcap.Claim) {
			c.Messages[0].Amount = assetcap.Units(5000)
			c.Messages[0].Index, c.Messages[0].Path, c.Total = 0, nil, 1
			editProof(func(sp *SourceProof) {
				sp.Headers[0].Outbox = shardcap.MerkleRoot([][]byte{c.Messages[0].ID(p.id)})
			})(c)
		}),
		"few-signatures": edit(editProof(func(sp *SourceProof) {
			// Drop trailing signers until one short of quorum.
			for len(sp.Certificate.Signatures) >= Quorum(xsMembers()) {
				sp.Certificate.Signatures = sp.Certificate.Signatures[:len(sp.Certificate.Signatures)-1]
				for i := len(sp.Certificate.Signers)*8 - 1; i >= 0; i-- {
					if sp.Certificate.Signers[i/8]&(0x80>>(i%8)) != 0 {
						sp.Certificate.Signers[i/8] &^= 0x80 >> (i % 8)
						break
					}
				}
			}
		})),
		"bad-signature": edit(editProof(func(sp *SourceProof) {
			sp.Certificate.Signatures[0] = ed25519.Sign(forgedKey, []byte("vote"))
		})),
		"foreign-certificate": edit(editProof(func(sp *SourceProof) {
			var other SourceProof
			_ = json.Unmarshal(reverse.Proof, &other)
			sp.Certificate = other.Certificate
		})),
		"non-adjacent-certificate": edit(editProof(func(sp *SourceProof) {
			sp.Certificate.Target.Height++
		})),
		"broken-chain": edit(editProof(func(sp *SourceProof) {
			sp.Headers = append([]composed.Header{sp.Headers[0]}, sp.Headers...)
		})),
	}
	engine := p.node(1).p.ExecutionModel().(*account.Engine)
	for name, c := range cases {
		tx, e := account.ClaimTransaction(dst, c)
		if e != nil {
			t.Fatalf("%s: %v", name, e)
		}
		if _, e = engine.CheckAdmission(p.ctx, p.state(1, false), tx, nil); !isRejected(e) {
			t.Fatalf("%s: forged claim admitted: %v", name, e)
		}
		if _, e = engine.Execute(p.ctx, p.state(1, false), []core.Transaction{tx}); !isRejected(e) {
			t.Fatalf("%s: forged claim executed: %v", name, e)
		}
		p.submit(1, tx)
	}
	// T-WS-6: a valid claim for shard 1 sent to shard 0.
	if tx, e := account.ClaimTransaction(p.chain(0), good); e == nil {
		if e = p.node(0).p.ExecutionModel().ValidateTransaction(p.ctx, tx); e == nil || !strings.Contains(e.Error(), "wrong shard") {
			t.Fatalf("misrouted claim accepted: %v", e)
		}
	}
	// Transfers with a misplaced destination shard (T-WS-3) never sign.
	u := p.users["alice"]
	for _, raw := range []account.Transaction{
		{Kind: account.KindTransfer, Shard: account.ShardID(1), DstShard: account.ShardID(2), Nonce: u.nonce + 1, To: p.users["bob"].addr, Amount: assetcap.Units(1)},
		{Kind: account.KindXTransfer, Shard: account.ShardID(1), Nonce: u.nonce + 1, To: p.users["carol"].addr, Amount: assetcap.Units(1)},
	} {
		if e := raw.Sign(p.ctx, suite.Key(u.key), p.chain(0)); e == nil {
			t.Fatalf("kind %d with destination %v signed", raw.Kind, raw.DstShard)
		}
	}
	p.steps(3)
	if p.balance("bob") != xsGenesis-60 || p.status(0, 1, 1) != shardcap.StatusFinalized {
		t.Fatal("forged claim credited", p.balance("bob"))
	}
	p.submit(1, p.claims(0, 1)...)
	p.waitStatus(0, 1, 1, shardcap.StatusDelivered, 8)
	if p.balance("bob") != xsGenesis-60+50 {
		t.Fatal(p.balance("bob"))
	}
	p.conserve()
}

func isRejected(e error) bool {
	var te *core.TransactionError
	if errors.As(e, &te) {
		return te.Disposition == core.TransactionRejected
	}
	return e != nil && errors.Is(e, core.ErrInvalidTransaction)
}

func mustClaim(t *testing.T, tx core.Transaction) shardcap.Claim {
	raw, e := account.Unwrap(tx)
	if e != nil || raw.Claim == nil {
		t.Fatal("not a claim", e)
	}
	return *raw.Claim
}

// subClaim keeps the first k messages of a claim.
func subClaim(t *testing.T, p *platform, tx core.Transaction, k int) core.Transaction {
	c := mustClaim(t, tx)
	c.Messages = c.Messages[:k]
	out, e := account.ClaimTransaction(p.chain(c.Messages[0].Dst-1), c)
	if e != nil {
		t.Fatal(e)
	}
	return out
}
