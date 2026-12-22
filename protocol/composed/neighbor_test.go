package composed_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/tests/testledger"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	pow "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	storage "github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
)

// outboundCounter emits one envelope per transaction labelled "hop:N",
// addressed to shard N as next hop and final destination.
type outboundCounter struct {
	counterModel
	platform [32]byte
	self     uint64
}

func (m outboundCounter) Execute(ctx context.Context, s core.StateReader, txs []core.Transaction) (model.Transition, error) {
	t, e := m.counterModel.Execute(ctx, s, txs)
	for _, tx := range txs {
		t.Receipts = append(t.Receipts, core.Receipt{TransactionID: tx.ID(), Data: []byte(tx.(testprotocol.Tx).Label)})
	}
	return t, e
}
func (m outboundCounter) OutboundEnvelopes(rs []core.Receipt) ([]shardcap.Envelope, error) {
	var out []shardcap.Envelope
	for i, r := range rs {
		next, ok := strings.CutPrefix(string(r.Data), "hop:")
		if !ok {
			continue
		}
		n, e := strconv.ParseUint(next, 10, 64)
		if e != nil {
			return nil, e
		}
		out = append(out, shardcap.Envelope{Version: shardcap.EnvelopeVersion, Platform: m.platform, Origin: m.self,
			OriginTx: sha256.Sum256([]byte(r.TransactionID)), Dst: uint64(n), NextHop: uint64(n), Payload: system.CrossShard.Message(system.Receive, shardcap.Transfer{Amount: assetcap.Units(uint64(i + 1))}.Encode()).Encode()})
	}
	return out, nil
}

// refSource answers with deterministic IDs up to slot upTo and records the
// predecessor each verification was asked to continue.
type refSource struct {
	upTo  uint64
	prevs map[string]core.ID
	// Back references answer from the registered chain of the asking shard
	// (its block at slot−K, local height slot−K−act), unless forged.
	k      uint64
	chains map[uint64]*neighborChain
	act    map[uint64]uint64
	forged map[string]core.ID
	asked  []string
	lists  map[core.ID][][]byte
}

func (s *refSource) BackReference(_ context.Context, shard uint64, slot uint64, id core.ID, to uint64) (core.ID, error) {
	key := fmt.Sprint(shard, "@", slot)
	s.asked = append(s.asked, key)
	if id != fakeRef(shard, slot) {
		return "", errors.New("unknown block")
	}
	if f, ok := s.forged[key]; ok {
		return f, nil
	}
	c := s.chains[to]
	if c == nil || slot < s.k+s.act[to] || slot-s.k-s.act[to] >= uint64(len(c.blocks)) {
		return "", shardcap.ErrUnavailable
	}
	return c.blocks[slot-s.k-s.act[to]].ID(), nil
}

// List answers the registered list of a fake reference, none otherwise.
func (s *refSource) List(_ context.Context, _ uint64, id core.ID) ([][]byte, error) {
	return s.lists[id], nil
}

func fakeRef(shard uint64, slot uint64) core.ID {
	sum := sha256.Sum256(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64([]byte("ref"), shard), slot))
	return core.ID(string(sum[:]))
}
func (s *refSource) Reference(_ context.Context, shard uint64, slot uint64) (core.ID, error) {
	if slot > s.upTo {
		return "", shardcap.ErrUnavailable
	}
	return fakeRef(shard, slot), nil
}
func (s *refSource) VerifyReference(ctx context.Context, shard uint64, slot uint64, id, prev core.ID) error {
	want, e := s.Reference(ctx, shard, slot)
	if e != nil {
		return e
	}
	if want != id {
		return errors.New("not canonical")
	}
	if s.prevs != nil {
		s.prevs[fmt.Sprint(shard, "@", slot)] = prev
	}
	return nil
}

const neighborGenesis = 1700000000

// treeLayout is shard self of a tree whose shards activate at act (nil:
// seven shards from slot 0), with genesis IDs derived by composing every
// shard's own protocol.
func treeLayout(t *testing.T, platform byte, self uint64, k uint64, act []uint64) *shardcap.Layout {
	if act == nil {
		act = make([]uint64, 7)
	}
	base := shardcap.Layout{Delay: k, PairMessages: 4}
	base.Platform[0] = platform
	placeholder := make([]core.ID, len(act))
	for i := range placeholder {
		placeholder[i] = core.ID(string(bytes.Repeat([]byte{1}, 32)))
	}
	ids := make([]core.ID, len(act))
	for i := range act {
		l := base
		l.Shard, l.Chains = uint64(i+1), shardcap.Table(act, placeholder)
		g, _, e := neighborProtocol(t, &l, nil).Genesis(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		ids[i] = g.ID()
	}
	l := base
	l.Shard, l.Chains = self, shardcap.Table(act, ids)
	return &l
}

type timedPow struct{ *pow.Rules }

func (timedPow) Timestamp(h uint64) (int64, error) { return neighborGenesis + int64(h), nil }
func neighborProtocol(t *testing.T, l *shardcap.Layout, refs shardcap.ReferenceSource) *composed.WorkProtocol {
	t.Helper()
	p, err := buildNeighborProtocol(l, refs)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func buildNeighborProtocol(l *shardcap.Layout, refs shardcap.ReferenceSource) (*composed.WorkProtocol, error) {
	name, m := "neighbor", outboundCounter{counterModel: counterModel{testprotocol.New("neighbor")}}
	if l != nil {
		name = fmt.Sprintf("neighbor/%d", l.Shard)
		m = outboundCounter{counterModel{testprotocol.New(name)}, l.Platform, l.Shard}
	}
	r, _ := pow.New(pow.Config{})
	clock := func() time.Time { return time.Unix(neighborGenesis, 0) }
	return composed.NewPoW(composed.Config{Network: name, GenesisTime: neighborGenesis, Clock: clock, Shard: l, References: refs}, m, timedPow{r}, r)
}

type neighborChain struct {
	t        *testing.T
	p        *composed.WorkProtocol
	ledger   *storage.KVStore
	executor *composed.Executor
	blocks   []core.Block
}

func newNeighborChain(t *testing.T, p *composed.WorkProtocol) *neighborChain {
	ledger, e := testledger.Open(storage.KVDeps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	executor, e := composed.NewExecutor(p, ledger)
	if e != nil {
		t.Fatal(e)
	}
	g, _, _ := p.Genesis(context.Background())
	return &neighborChain{t: t, p: p, ledger: ledger, executor: executor, blocks: []core.Block{g}}
}

// build drafts, executes, finalizes and seals a block on the head without
// importing it.
func (c *neighborChain) build(txs ...core.Transaction) (core.Block, core.ExecutionResult, error) {
	ctx := context.Background()
	parent := c.blocks[len(c.blocks)-1]
	draft, e := c.p.Draft(ctx, parent, txs)
	if e != nil {
		return nil, core.ExecutionResult{}, e
	}
	snap, e := c.ledger.Snapshot(ctx, parent.ID())
	if e != nil {
		return nil, core.ExecutionResult{}, e
	}
	defer snap.Close()
	r, e := c.executor.Execute(ctx, snap, draft)
	if e != nil {
		return nil, r, e
	}
	b, e := c.p.Finalize(ctx, draft, r)
	if e != nil {
		return nil, r, e
	}
	if b, e = c.p.Seal(ctx, b); e != nil {
		return nil, r, e
	}
	r.BlockID = b.ID()
	return b, r, nil
}

func (c *neighborChain) extend(txs ...core.Transaction) core.Block {
	c.t.Helper()
	b, r, e := c.build(txs...)
	if e != nil {
		c.t.Fatal(e)
	}
	if _, e = c.ledger.Import(context.Background(), c.blocks[len(c.blocks)-1].ID(), b, r); e != nil {
		c.t.Fatal(e)
	}
	c.blocks = append(c.blocks, b)
	return b
}

// candidate rechecks the block at height h after mutate, against its stored
// parent, through both header and candidate validation.
func (c *neighborChain) candidate(h uint64, mutate func(*composed.Header)) error {
	v, _ := composed.Unwrap(c.blocks[h])
	mutate(&v.Header)
	b, e := composed.Wrap(v)
	if e != nil {
		return e
	}
	ctx := context.Background()
	if e = c.p.ValidateSeal(ctx, c.ledger, c.blocks[h-1], b); e != nil {
		return e
	}
	return c.p.ValidateCandidate(ctx, c.ledger, c.blocks[h-1], b)
}

func links(b core.Block) composed.NeighborRefs {
	v, _ := composed.Unwrap(b)
	return v.Header.NeighborRefs
}

func ref(b core.Block, d int) []byte {
	l := links(b)
	if l[d] == ([32]byte{}) {
		return nil
	}
	return l[d][:]
}

func TestLinksAcrossWindow(t *testing.T) {
	for _, k := range []uint64{1, 30} {
		t.Run(fmt.Sprint("K=", k), func(t *testing.T) {
			layout := treeLayout(t, 0xaa, 2, k, nil)
			src := &refSource{upTo: 1, prevs: map[string]core.ID{}, k: k}
			c := newNeighborChain(t, neighborProtocol(t, layout, src))
			src.chains = map[uint64]*neighborChain{2: c}
			// h = 0: three live directions (1, 4, 5) committing empty lists.
			g := links(c.blocks[0])
			if len(g) != 3 {
				t.Fatalf("genesis links %v", g)
			}
			if g != (composed.NeighborRefs{}) {
				t.Fatal("nonzero genesis references")
			}
			for uint64(len(c.blocks)) < k+2 {
				c.extend()
			}
			// h = K−1 (when above genesis): no references.
			if k > 1 {
				if ref(c.blocks[k-1], shardcap.Left) != nil {
					t.Fatal("reference below K")
				}
				if e := c.candidate(k-1, func(h *composed.Header) { h.NeighborRefs[1] = [32]byte([]byte(layout.Genesis(4))) }); e == nil {
					t.Fatal("accepted a reference below K")
				}
			}
			// h = K: exactly the neighbor genesis blocks, parent/left/right.
			for d, n := range []uint64{1, 4, 5} {
				if string(ref(c.blocks[k], d)) != string(layout.Genesis(n)) {
					t.Fatalf("h=K direction %d does not reference genesis of %d", d, n)
				}
			}
			foreign := treeLayout(t, 0xbb, 2, k, nil) // same shape, other platform
			for name, mutate := range map[string]func(*composed.Header){
				"missing link": func(h *composed.Header) { h.NeighborRefs[2] = [32]byte{} },
				"swapped":      func(h *composed.Header) { h.NeighborRefs[0], h.NeighborRefs[1] = h.NeighborRefs[1], h.NeighborRefs[0] },
				"zero":         func(h *composed.Header) { h.NeighborRefs[1] = [32]byte{} },
				"foreign":      func(h *composed.Header) { h.NeighborRefs[0] = [32]byte([]byte(foreign.Genesis(1))) },
				"later":        func(h *composed.Header) { h.NeighborRefs[2] = [32]byte([]byte(fakeRef(5, 1))) },
				"view":         func(h *composed.Header) { h.View = 1 },
				"timeout":      func(h *composed.Header) { h.Timeout = []byte{1} },
				"no links":     func(h *composed.Header) { h.NeighborRefs = composed.NeighborRefs{} },
			} {
				if e := c.candidate(k, mutate); e == nil {
					t.Errorf("h=K %s accepted", name)
				} else if errors.Is(e, shardcap.ErrUnavailable) {
					t.Errorf("h=K %s reported as unavailable: %v", name, e)
				}
			}
			// h = K+1: the source's blocks at slot 1, continuing the genesis.
			if string(ref(c.blocks[k+1], shardcap.Left)) != string(fakeRef(4, 1)) {
				t.Fatal("h=K+1 reference")
			}
			if e := c.candidate(k+1, func(*composed.Header) {}); e != nil {
				t.Fatal(e)
			}
			if src.prevs["4@1"] != layout.Genesis(4) {
				t.Fatal("continuity: slot 1 must continue the genesis reference")
			}
			if e := c.candidate(k+1, func(h *composed.Header) { h.NeighborRefs[1] = [32]byte([]byte(fakeRef(4, 0))) }); e == nil || errors.Is(e, shardcap.ErrUnavailable) {
				t.Fatalf("wrong reference: %v", e)
			}
			if e := c.candidate(k+1, func(h *composed.Header) { h.NeighborRefs[0], h.NeighborRefs[1] = h.NeighborRefs[1], h.NeighborRefs[0] }); e == nil {
				t.Fatal("misordered links accepted")
			}
			// References are part of the block identity (and the sealed header).
			v, _ := composed.Unwrap(c.blocks[k+1])
			v.Header.NeighborRefs[2] = [32]byte([]byte(fakeRef(5, 2)))
			if moved, _ := composed.Wrap(v); moved.ID() == c.blocks[k+1].ID() {
				t.Fatal("references outside the block ID")
			}
			// Missing neighbor data is retryable, never a verdict.
			blind := &neighborChain{t: t, p: neighborProtocol(t, layout, nil), ledger: c.ledger, blocks: c.blocks}
			if e := blind.candidate(k+1, func(*composed.Header) {}); !errors.Is(e, shardcap.ErrUnavailable) {
				t.Fatalf("no source: %v", e)
			}
			if e := blind.candidate(k, func(*composed.Header) {}); e != nil {
				t.Fatalf("h=K needs no source: %v", e)
			}
			// Drafting waits: no proposal this tick, never a fatal error.
			if _, _, e := c.build(); !errors.Is(e, core.ErrNoProposal) || !strings.Contains(e.Error(), shardcap.ErrUnavailable.Error()) {
				t.Fatalf("drafting K+2 without data: %v", e)
			}
			src.upTo = 2
			c.extend()
			if src.prevs["5@2"] != fakeRef(5, 1) {
				t.Fatal("continuity: slot 2 must continue slot 1")
			}
		})
	}
	// A leaf: only the parent direction exists; the others are null.
	leaf := newNeighborChain(t, neighborProtocol(t, treeLayout(t, 0xaa, 4, 1, nil), nil))
	leaf.extend()
	if l := links(leaf.blocks[1]); l[0] == ([32]byte{}) || l[1] != ([32]byte{}) || l[2] != ([32]byte{}) {
		t.Fatalf("leaf links %+v", l)
	}
	if e := leaf.candidate(1, func(h *composed.Header) { h.NeighborRefs[1] = [32]byte{1} }); e == nil {
		t.Fatal("link without a neighbor accepted")
	}
}

func TestDerivedNeighborOutputs(t *testing.T) {
	layout := treeLayout(t, 0xaa, 2, 30, nil)
	c := newNeighborChain(t, neighborProtocol(t, layout, nil))
	b := c.extend(testprotocol.Tx{Label: "hop:4", Body: []byte{1}}, testprotocol.Tx{Label: "local"}, testprotocol.Tx{Label: "hop:1"}, testprotocol.Tx{Label: "hop:4", Body: []byte{2}})
	v, _ := composed.Unwrap(b)

	ctx := context.Background()
	snap, _ := c.ledger.Snapshot(ctx, c.blocks[0].ID())
	r, e := c.executor.Execute(ctx, snap, b)
	snap.Close()
	if e != nil {
		t.Fatal(e)
	}
	outs, e := c.p.Outputs(1, r.Receipts)
	if e != nil || len(outs[0]) != 1 || len(outs[1]) != 2 || outs[2] != nil {
		t.Fatalf("outputs %+v %v", outs, e)
	}
	for d, n := range []uint64{1, 4, 5} {
		items, err := c.p.NeighborList(ctx, c.ledger, b, n)
		if err != nil || len(items) != len(outs[d]) {
			t.Fatal(err)
		}
		for i, m := range outs[d] {
			if !bytes.Equal(items[i], m.Encode()) {
				t.Fatal("wrong message order")
			}
		}
	}
	if v.Header.NeighborRefs != (composed.NeighborRefs{}) {
		t.Fatal("unexpected references")
	}
	if _, _, e = c.build(testprotocol.Tx{Label: "hop:3"}); e == nil || !strings.Contains(e.Error(), "off its route") {
		t.Fatalf("non-neighbor hop: %v", e)
	}

}

// Shard 8 anchors its genesis in shard 4 at E-K. The reverse edge
// references genesis only at E+K.
func TestActivationLinks(t *testing.T) {
	const e, k = 4, 3
	before := treeLayout(t, 0xaa, 4, k, nil)
	prefix := newNeighborChain(t, neighborProtocol(t, before, nil))
	anchor := prefix.extend().ID()
	grown := before.Clone()
	grown.Chains[8] = shardcap.Chain{Activation: e, ParentBlock: anchor}
	childLayout := grown.Clone()
	childLayout.Shard = 8
	for _, bad := range []core.ID{"", core.ID(make([]byte, shardcap.HashSize))} {
		invalid := childLayout.Clone()
		invalid.Chains[8] = shardcap.Chain{Activation: e, ParentBlock: bad}
		if _, err := buildNeighborProtocol(invalid, nil); err == nil {
			t.Fatal("accepted dynamic genesis without a parent block")
		}
	}
	genesis, _, err := neighborProtocol(t, childLayout, nil).Genesis(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	entry := grown.Chains[8]
	entry.Genesis = genesis.ID()
	grown.Chains[8] = entry
	childLayout.Chains[8] = entry
	if before.Genesis(4) != grown.Genesis(4) {
		t.Fatal("appending shard 8 changed shard 4's genesis")
	}
	src := &refSource{upTo: 100, prevs: map[string]core.ID{}, k: k, act: map[uint64]uint64{8: e}}
	old := newNeighborChain(t, neighborProtocol(t, grown, src))
	src.chains = map[uint64]*neighborChain{4: old}
	for len(old.blocks) <= e+2*k+1 {
		old.extend()
	}
	if ref(old.blocks[e-1], shardcap.Left) != nil {
		t.Fatal("link to shard 8 before E")
	}
	if l := links(old.blocks[e])[1]; l != ([32]byte{}) {
		t.Fatalf("slot E link %+v", l)
	}
	if ref(old.blocks[e+k-1], shardcap.Left) != nil {
		t.Fatal("reference before E+K")
	}
	if string(ref(old.blocks[e+k], shardcap.Left)) != string(grown.Genesis(8)) {
		t.Fatal("slot E+K must reference shard 8's genesis")
	}
	if string(ref(old.blocks[e+k+1], shardcap.Left)) != string(fakeRef(8, e+1)) || src.prevs[fmt.Sprint(8, "@", e+1)] != grown.Genesis(8) {
		t.Fatal("slot E+K+1 must continue from the genesis reference")
	}
	if string(ref(old.blocks[e+2*k], shardcap.Left)) != string(fakeRef(8, e+k)) {
		t.Fatal("slot E+2K reference")
	}
	if e := old.candidate(e+k-1, func(h *composed.Header) { h.NeighborRefs[1] = [32]byte([]byte(grown.Genesis(8))) }); e == nil {
		t.Fatal("early reference to the new shard accepted")
	}
	if e := old.candidate(e-1, func(h *composed.Header) { h.NeighborRefs[1] = [32]byte{1} }); e == nil {
		t.Fatal("link to a shard that does not exist yet accepted")
	}
	// The first post-genesis block continues the genesis parent reference.
	child := newNeighborChain(t, neighborProtocol(t, childLayout, src))
	src.chains[8] = child
	g := links(child.blocks[0])
	if g != (composed.NeighborRefs{shardcap.Parent: [32]byte([]byte(anchor))}) {
		t.Fatalf("new chain genesis links %+v", g)
	}
	for len(child.blocks) <= k+1 {
		child.extend()
	}
	if string(ref(child.blocks[k], shardcap.Parent)) != string(fakeRef(4, e)) || src.prevs[fmt.Sprint(4, "@", e)] != fakeRef(4, e-1) || src.prevs[fmt.Sprint(4, "@", e+1-k)] != anchor {
		t.Fatal("first reference of the new chain")
	}
	if src.prevs[fmt.Sprint(4, "@", e+1)] != fakeRef(4, e) {
		t.Fatal("second reference of the new chain must continue the first")
	}
}

func TestLayoutBindsGenesisAndCodec(t *testing.T) {
	ctx := context.Background()
	genesis := func(l *shardcap.Layout) core.ID {
		g, _, _ := neighborProtocol(t, l, nil).Genesis(ctx)
		return g.ID()
	}
	ids := map[core.ID]string{genesis(nil): "unsharded"}
	for name, l := range map[string]*shardcap.Layout{
		"base":     treeLayout(t, 0xaa, 2, 30, nil),
		"delay":    treeLayout(t, 0xaa, 2, 1, nil),
		"platform": treeLayout(t, 0xbb, 2, 30, nil),
		"pairs":    func() *shardcap.Layout { l := treeLayout(t, 0xaa, 2, 30, nil); l.PairMessages = 9; return l }(),
	} {
		id := genesis(l)
		if other, dup := ids[id]; dup {
			t.Fatalf("%s and %s share a genesis", name, other)
		}
		ids[id] = name
	}
	// Two nodes assembling the same layout agree on genesis, encoding and IDs.
	srcA, srcB := &refSource{upTo: 5, k: 1}, &refSource{upTo: 5, k: 1}
	a := newNeighborChain(t, neighborProtocol(t, treeLayout(t, 0xaa, 2, 1, nil), srcA))
	b := newNeighborChain(t, neighborProtocol(t, treeLayout(t, 0xaa, 2, 1, nil), srcB))
	srcA.chains, srcB.chains = map[uint64]*neighborChain{2: a}, map[uint64]*neighborChain{2: b}
	for i := range 3 {
		tx := testprotocol.Tx{Label: "hop:5", Body: []byte{byte(i)}}
		x, y := a.extend(tx), b.extend(tx)
		ex, _ := a.p.EncodeBlock(x)
		ey, _ := b.p.EncodeBlock(y)
		if x.ID() != y.ID() || !bytes.Equal(ex, ey) {
			t.Fatal("nodes disagree on block encoding")
		}
		back, e := b.p.DecodeBlock(ex)
		if e != nil || back.ID() != x.ID() || len(links(back)) != 3 {
			t.Fatalf("decode: %v", e)
		}
	}
	// Unused directions encode as fixed zero hashes.
	leaf := newNeighborChain(t, neighborProtocol(t, treeLayout(t, 0xaa, 4, 1, nil), nil))
	raw, _ := leaf.p.EncodeBlock(leaf.blocks[0])
	if !strings.Contains(string(raw), "NeighborRefs") || strings.Contains(string(raw), "Links") {
		t.Fatalf("leaf genesis encoding %s", raw)
	}
	// Blocks of a chain without (or with another) layout never decode.
	plain := newNeighborChain(t, neighborProtocol(t, nil, nil))
	raw, _ = plain.p.EncodeBlock(plain.extend())
	if _, e := a.p.DecodeBlock(raw); e == nil {
		t.Fatal("decoded a block of an unsharded chain")
	}
	if links(plain.blocks[1]) != (composed.NeighborRefs{}) {
		t.Fatal("unsharded block carries links")
	}
	if e := plain.candidate(1, func(h *composed.Header) { h.NeighborRefs[0] = [32]byte{1} }); e == nil {
		t.Fatal("unsharded chain accepted links")
	}
	// A one-shard platform: three null links.
	solo := newNeighborChain(t, neighborProtocol(t, treeLayout(t, 0xaa, 1, 1, []uint64{0}), nil))
	if l := links(solo.extend()); l != (composed.NeighborRefs{}) {
		t.Fatalf("solo links %+v", l)
	}
	bad := treeLayout(t, 0xaa, 2, 30, nil)
	bad.Chains[4] = shardcap.Chain{}
	r, _ := pow.New(pow.Config{})
	if _, e := composed.NewPoW(composed.Config{Network: "x", GenesisTime: neighborGenesis, Shard: bad}, outboundCounter{counterModel: counterModel{testprotocol.New("x")}}, r, r); e == nil {
		t.Fatal("accepted an incomplete layout")
	}
}

// TestBackReference: from slot 2K on, A[h] → B[h−K] requires B[h−K]'s
// reference back to equal A's own ancestor at h−2K (A160 → B130 → A100).
// Below 2K nothing is asked; a back reference into another branch of A, or
// one that is unavailable, rejects or defers the block.
func TestBackReference(t *testing.T) {
	for _, k := range []uint64{1, 3} {
		t.Run(fmt.Sprint("K=", k), func(t *testing.T) {
			layout := treeLayout(t, 0xaa, 2, k, nil)
			src := &refSource{upTo: 100, prevs: map[string]core.ID{}, k: k}
			c := newNeighborChain(t, neighborProtocol(t, layout, src))
			src.chains = map[uint64]*neighborChain{2: c}
			for uint64(len(c.blocks)) <= 2*k {
				c.extend()
			}
			for _, a := range src.asked {
				var shard, slot uint64
				fmt.Sscanf(a, "%d@%d", &shard, &slot)
				if slot < k {
					t.Fatalf("back reference asked below 2K: %s", a)
				}
			}
			src.asked = nil
			// h = 2K−1: no back reference exists yet, even a forged one is not read.
			src.forged = map[string]core.ID{fmt.Sprint(4, "@", k-1): fakeRef(10, 9)}
			if e := c.candidate(2*k-1, func(*composed.Header) {}); e != nil {
				t.Fatalf("h=2K−1: %v", e)
			}
			src.forged = nil
			// h = 2K: every neighbor's slot-K block must point back at A's block at slot 0 (genesis).
			src.asked = nil
			if e := c.candidate(2*k, func(*composed.Header) {}); e != nil {
				t.Fatalf("h=2K: %v", e)
			}
			if asked := slices.Compact(slices.Sorted(slices.Values(src.asked))); len(asked) != 3 {
				t.Fatalf("h=2K asked %v", asked)
			}
			// A wrong ancestor: B[K] built on another branch of A.
			src.forged = map[string]core.ID{fmt.Sprint(4, "@", k): fakeRef(2, 0)}
			e := c.candidate(2*k, func(*composed.Header) {})
			if !errors.Is(e, chaincap.ErrDependency) || errors.Is(e, shardcap.ErrUnavailable) || !strings.Contains(e.Error(), "another branch") {
				t.Fatalf("wrong ancestor: %v", e)
			}
			// h = 2K+1 compares with A's block at slot 1, not the genesis.
			c.extend()
			src.forged = map[string]core.ID{fmt.Sprint(1, "@", k+1): c.blocks[0].ID()}
			if e = c.candidate(2*k+1, func(*composed.Header) {}); e == nil || !strings.Contains(e.Error(), "another branch") {
				t.Fatalf("stale ancestor at 2K+1: %v", e)
			}
			src.forged = nil
			if e = c.candidate(2*k+1, func(*composed.Header) {}); e != nil {
				t.Fatal(e)
			}
			// Missing back data defers instead of deciding.
			src.chains = nil
			if e = c.candidate(2*k+1, func(*composed.Header) {}); !errors.Is(e, shardcap.ErrUnavailable) {
				t.Fatalf("unavailable back reference: %v", e)
			}
			if _, _, e = c.build(); e != nil {
				t.Fatalf("drafting reads no back references: %v", e)
			}
		})
	}
}

type blockReceiptReader struct {
	core.ChainStore
	calls    int
	parent   core.ID
	receipts []core.Receipt
}

func (r *blockReceiptReader) Receipt(context.Context, core.ID) (core.Receipt, error) {
	panic("per-transaction read")
}
func (r *blockReceiptReader) ReceiptBlock(_ context.Context, _ core.ID) (core.ID, []core.Receipt, error) {
	r.calls++
	return r.parent, r.receipts, nil
}
func TestBatchNeighborOutputs(t *testing.T) {
	ctx := context.Background()
	layout := treeLayout(t, 0xaa, 2, 30, nil)
	c := newNeighborChain(t, neighborProtocol(t, layout, nil))
	b := c.extend(testprotocol.Tx{Label: "hop:4", Body: []byte{1}}, testprotocol.Tx{Label: "local"}, testprotocol.Tx{Label: "hop:1"})
	parent, rs, err := c.ledger.ReceiptBlock(ctx, b.ID())
	if err != nil || len(rs) != 3 {
		t.Fatal(len(rs), err)
	}
	p := neighborProtocol(t, layout, nil)
	r := &blockReceiptReader{parent: "wrong", receipts: rs}
	if _, e := p.NeighborList(ctx, r, b, 4); e == nil {
		t.Fatal("wrong parent accepted")
	}
	r.parent = parent
	r.receipts = rs[:2]
	if _, e := p.NeighborList(ctx, r, b, 4); e == nil {
		t.Fatal("wrong receipt root accepted")
	}
	r.receipts = rs
	r.calls = 0
	for _, hop := range []uint64{4, 1, 4} {
		items, err := p.NeighborList(ctx, r, b, hop)
		if err != nil || len(items) != 1 || r.calls != 1 {
			t.Fatal(hop, len(items), err, r.calls)
		}
		if _, err = shardcap.DecodeEnvelope(items[0], layout.Platform, 2); err != nil {
			t.Fatal(err)
		}
		clear(items[0])
	}
}
