package composed_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	pow "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	storage "github.com/lengzhao/GoChainKit/storage"
)

// outboundCounter emits one transfer per transaction labelled "hop:N".
type outboundCounter struct{ counterModel }

func (m outboundCounter) Execute(ctx context.Context, s core.StateReader, txs []core.Transaction) (model.Transition, error) {
	t, e := m.counterModel.Execute(ctx, s, txs)
	for _, tx := range txs {
		t.Receipts = append(t.Receipts, core.Receipt{TransactionID: tx.ID(), Data: []byte(tx.(testprotocol.Tx).Label)})
	}
	return t, e
}
func (outboundCounter) OutboundTransfers(rs []core.Receipt) ([]shardcap.Transfer, error) {
	var out []shardcap.Transfer
	for i, r := range rs {
		next, ok := strings.CutPrefix(string(r.Data), "hop:")
		if !ok {
			continue
		}
		n, e := strconv.ParseUint(next, 10, 32)
		if e != nil {
			return nil, e
		}
		out = append(out, shardcap.Transfer{Origin: 1, OriginTx: sha256.Sum256([]byte(r.TransactionID)), Dst: uint32(n), Amount: uint64(i + 1), NextHop: uint32(n)})
	}
	return out, nil
}

// refSource answers with deterministic IDs for heights it knows.
type refSource struct{ upTo uint64 }

func fakeRef(shard uint32, h uint64) core.ID {
	sum := sha256.Sum256(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32([]byte("ref"), shard), h))
	return core.ID(string(sum[:]))
}
func (s refSource) Reference(_ context.Context, shard uint32, h uint64) (core.ID, error) {
	if h > s.upTo {
		return "", shardcap.ErrUnavailable
	}
	return fakeRef(shard, h), nil
}
func (s refSource) VerifyReference(ctx context.Context, shard uint32, h uint64, id core.ID) error {
	want, e := s.Reference(ctx, shard, h)
	if e != nil {
		return e
	}
	if want != id {
		return errors.New("not canonical")
	}
	return nil
}

const neighborGenesis = 1700000000

// sevenLayout is shard self of a seven-shard tree with delay k; neighbor
// genesis IDs are derived by composing the neighbors' own protocols.
func sevenLayout(t *testing.T, platform byte, self uint32, k uint64) *shardcap.Layout {
	tree := map[uint32][]uint32{0: {1, 2}, 1: {0, 3, 4}, 2: {0, 5, 6}, 3: {1}, 4: {1}, 5: {2}, 6: {2}}
	l := &shardcap.Layout{Shard: self, Neighbors: tree[self], Delay: k}
	l.Platform[0] = platform
	for range l.Neighbors {
		l.BucketLimits = append(l.BucketLimits, 8)
	}
	for _, n := range l.Neighbors {
		other := &shardcap.Layout{Platform: l.Platform, Shard: n, Neighbors: tree[n], Delay: k}
		for range other.Neighbors {
			other.BucketLimits = append(other.BucketLimits, 8)
			other.Genesis = append(other.Genesis, core.ID(string(bytes.Repeat([]byte{1}, 32))))
		}
		p := neighborProtocol(t, other, nil)
		g, _, e := p.Genesis(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		l.Genesis = append(l.Genesis, g.ID())
	}
	return l
}

func neighborProtocol(t *testing.T, l *shardcap.Layout, refs shardcap.ReferenceSource) *composed.WorkProtocol {
	name := "neighbor"
	if l != nil {
		name = fmt.Sprintf("neighbor/%d", l.Shard)
	}
	r, _ := pow.New(pow.Config{})
	clock := func() time.Time { return time.Unix(neighborGenesis, 0) }
	p, e := composed.NewPoW(composed.Config{Network: name, GenesisTime: neighborGenesis, Clock: clock, Shard: l, References: refs}, outboundCounter{counterModel{testprotocol.New(name)}}, r, r)
	if e != nil {
		t.Fatal(e)
	}
	return p
}

type neighborChain struct {
	t        *testing.T
	p        *composed.WorkProtocol
	ledger   *storage.MemoryStore
	executor *composed.Executor
	blocks   []core.Block
}

func newNeighborChain(t *testing.T, p *composed.WorkProtocol) *neighborChain {
	ledger, e := storage.NewMemory(storage.MemoryConfig{}, storage.Deps{Protocol: p})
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

// candidate rechecks b at height h after mutate, against its stored parent.
func (c *neighborChain) candidate(h uint64, mutate func(*composed.Header)) error {
	v, _ := composed.Unwrap(c.blocks[h])
	mutate(&v.Header)
	b, e := composed.Wrap(v)
	if e != nil {
		return e
	}
	ctx := context.Background()
	if e = c.p.ValidateCandidate(ctx, c.ledger, c.blocks[h-1], b); e != nil {
		return e
	}
	return c.p.ValidateSeal(ctx, c.ledger, c.blocks[h-1], b)
}

func neighbors(b core.Block) [][]byte {
	v, _ := composed.Unwrap(b)
	return v.Header.Neighbors
}

func TestNeighborReferencesAcrossWindow(t *testing.T) {
	for _, k := range []uint64{1, 30} {
		t.Run(fmt.Sprint("K=", k), func(t *testing.T) {
			layout := sevenLayout(t, 0xaa, 1, k)
			c := newNeighborChain(t, neighborProtocol(t, layout, refSource{upTo: 1}))
			// h = 0: genesis has no references but commits its empty buckets.
			g, _ := composed.Unwrap(c.blocks[0])
			empty, _ := layout.Buckets(nil)
			want, _ := layout.OutboxRoot(0, empty)
			if g.Header.Neighbors != nil || len(g.Header.Outbox) != 32 || !bytes.Equal(g.Header.Outbox, want) {
				t.Fatalf("genesis neighbors %x outbox %x", g.Header.Neighbors, g.Header.Outbox)
			}
			for uint64(len(c.blocks)) < k+2 {
				c.extend()
			}
			// h = K−1 (when above genesis): no references allowed.
			if k > 1 {
				if neighbors(c.blocks[k-1]) != nil {
					t.Fatal("references below K")
				}
				if e := c.candidate(k-1, func(h *composed.Header) { h.Neighbors = [][]byte{[]byte(layout.Genesis[0])} }); e == nil {
					t.Fatal("accepted references below K")
				}
			}
			// h = K: exactly the neighbor genesis blocks in ascending order.
			atK := neighbors(c.blocks[k])
			if len(atK) != 3 || string(atK[0]) != string(layout.Genesis[0]) || string(atK[2]) != string(layout.Genesis[2]) {
				t.Fatalf("references at K: %x", atK)
			}
			foreign := sevenLayout(t, 0xbb, 1, k) // same shape, other platform
			for name, mutate := range map[string]func(*composed.Header){
				"missing": func(h *composed.Header) { h.Neighbors = h.Neighbors[:2] },
				"extra":   func(h *composed.Header) { h.Neighbors = append(h.Neighbors, h.Neighbors[0]) },
				"order":   func(h *composed.Header) { h.Neighbors[0], h.Neighbors[1] = h.Neighbors[1], h.Neighbors[0] },
				"zero":    func(h *composed.Header) { h.Neighbors[1] = make([]byte, 32) },
				"short":   func(h *composed.Header) { h.Neighbors[1] = h.Neighbors[1][:31] },
				"none":    func(h *composed.Header) { h.Neighbors = nil },
				"foreign": func(h *composed.Header) { h.Neighbors[0] = []byte(foreign.Genesis[0]) },
				"later":   func(h *composed.Header) { h.Neighbors[2] = []byte(fakeRef(4, 1)) },
			} {
				if e := c.candidate(k, mutate); e == nil {
					t.Errorf("h=K %s accepted", name)
				} else if errors.Is(e, shardcap.ErrUnavailable) {
					t.Errorf("h=K %s reported as unavailable: %v", name, e)
				}
			}
			// h = K+1: the source's canonical blocks at height 1.
			above := neighbors(c.blocks[k+1])
			if len(above) != 3 || string(above[1]) != string(fakeRef(3, 1)) {
				t.Fatalf("references at K+1: %x", above)
			}
			if e := c.candidate(k+1, func(h *composed.Header) { h.Neighbors[1] = []byte(fakeRef(3, 0)) }); e == nil || errors.Is(e, shardcap.ErrUnavailable) {
				t.Fatalf("wrong reference: %v", e)
			}
			if e := c.candidate(k+1, func(h *composed.Header) { h.Neighbors[0], h.Neighbors[1] = h.Neighbors[1], h.Neighbors[0] }); e == nil {
				t.Fatal("misordered references accepted")
			}
			// The references are part of the block identity (and so of the
			// sealed header).
			v, _ := composed.Unwrap(c.blocks[k+1])
			v.Header.Neighbors[2] = []byte(fakeRef(4, 2))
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
			if _, _, e := c.build(); !errors.Is(e, shardcap.ErrUnavailable) {
				t.Fatalf("drafting K+2 without data: %v", e)
			}
		})
	}
}

func TestBucketOutboxCommitment(t *testing.T) {
	layout := sevenLayout(t, 0xaa, 1, 30)
	c := newNeighborChain(t, neighborProtocol(t, layout, nil))
	b := c.extend(testprotocol.Tx{Label: "hop:3", Body: []byte{1}}, testprotocol.Tx{Label: "local"}, testprotocol.Tx{Label: "hop:0"}, testprotocol.Tx{Label: "hop:3", Body: []byte{2}})
	v, _ := composed.Unwrap(b)
	ctx := context.Background()
	snap, _ := c.ledger.Snapshot(ctx, c.blocks[0].ID())
	r, e := c.executor.Execute(ctx, snap, b)
	snap.Close()
	if e != nil {
		t.Fatal(e)
	}
	buckets, e := c.p.Buckets(1, r.Receipts)
	if e != nil || len(buckets) != 3 || len(buckets[0].Transfers) != 1 || len(buckets[1].Transfers) != 2 || buckets[2].Transfers != nil {
		t.Fatalf("buckets %+v %v", buckets, e)
	}
	want, _ := layout.OutboxRoot(1, buckets)
	if !bytes.Equal(v.Header.Outbox, want) {
		t.Fatal("header does not commit the buckets")
	}
	// Each bucket verifies against the header for its receiver.
	hashes, _ := layout.BucketHashes(1, buckets)
	for i, n := range layout.Neighbors {
		path, _ := shardcap.MerkleProof(hashes, i)
		if e = shardcap.VerifyBucket(layout.Platform, 1, layout.Neighbors, 1, n, v.Header.Outbox, shardcap.BucketProof{Transfers: buckets[i].Transfers, Path: path}); e != nil {
			t.Fatalf("bucket %d: %v", n, e)
		}
	}
	r.BlockID = b.ID()
	// A wrong outbox fails full validation even with a correct execution.
	v.Header.Outbox = hashes[0]
	forged, _ := composed.Wrap(v)
	r.BlockID = forged.ID()
	if e = c.p.ValidateProposal(ctx, c.ledger, c.blocks[0], forged, r); e == nil || !strings.Contains(e.Error(), "outbox") {
		t.Fatalf("forged outbox: %v", e)
	}
	// Blocks without transfers still commit their (empty) buckets.
	if v, _ := composed.Unwrap(c.extend()); len(v.Header.Outbox) != 32 {
		t.Fatal("empty block omitted its buckets")
	}
	if _, _, e = c.build(testprotocol.Tx{Label: "hop:2"}); e == nil || !strings.Contains(e.Error(), "not a neighbor") {
		t.Fatalf("non-neighbor hop: %v", e)
	}
	if _, _, e = c.p.Outbox(b, r.Receipts); e == nil {
		t.Fatal("claim outbox served under a shard layout")
	}
}

func TestLayoutBindsGenesisAndCodec(t *testing.T) {
	ctx := context.Background()
	genesis := func(l *shardcap.Layout) core.ID {
		g, _, _ := neighborProtocol(t, l, nil).Genesis(ctx)
		return g.ID()
	}
	base := sevenLayout(t, 0xaa, 1, 30)
	ids := map[core.ID]string{genesis(nil): "unsharded"}
	for name, l := range map[string]*shardcap.Layout{
		"base":     base,
		"delay":    sevenLayout(t, 0xaa, 1, 1),
		"platform": sevenLayout(t, 0xbb, 1, 30),
		"limits":   func() *shardcap.Layout { l := sevenLayout(t, 0xaa, 1, 30); l.BucketLimits[1] = 9; return l }(),
	} {
		id := genesis(l)
		if other, dup := ids[id]; dup {
			t.Fatalf("%s and %s share a genesis", name, other)
		}
		ids[id] = name
	}
	// Two nodes assembling the same layout agree on genesis, encoding and IDs.
	a := newNeighborChain(t, neighborProtocol(t, sevenLayout(t, 0xaa, 1, 1), refSource{upTo: 5}))
	b := newNeighborChain(t, neighborProtocol(t, sevenLayout(t, 0xaa, 1, 1), refSource{upTo: 5}))
	for i := range 3 {
		tx := testprotocol.Tx{Label: "hop:4", Body: []byte{byte(i)}}
		x, y := a.extend(tx), b.extend(tx)
		ex, _ := a.p.EncodeBlock(x)
		ey, _ := b.p.EncodeBlock(y)
		if x.ID() != y.ID() || !bytes.Equal(ex, ey) {
			t.Fatal("nodes disagree on block encoding")
		}
		back, e := b.p.DecodeBlock(ex)
		if e != nil || back.ID() != x.ID() || len(neighbors(back)) != 3 {
			t.Fatalf("decode: %v", e)
		}
	}
	// Blocks of a chain without (or with another) layout never decode.
	plain := newNeighborChain(t, neighborProtocol(t, nil, nil))
	raw, _ := plain.p.EncodeBlock(plain.extend())
	if _, e := a.p.DecodeBlock(raw); e == nil {
		t.Fatal("decoded a block of an unsharded chain")
	}
	if neighbors(plain.blocks[1]) != nil {
		t.Fatal("unsharded block carries references")
	}
	// A shard without neighbors (one-shard platform) commits nothing extra.
	solo := newNeighborChain(t, neighborProtocol(t, &shardcap.Layout{Platform: base.Platform, Delay: 1}, nil))
	if v, _ := composed.Unwrap(solo.extend()); v.Header.Neighbors != nil || v.Header.Outbox != nil {
		t.Fatal("solo shard header")
	}
	if e := plain.candidate(1, func(h *composed.Header) { h.Neighbors = [][]byte{make([]byte, 32)} }); e == nil {
		t.Fatal("unsharded chain accepted references")
	}
	bad := sevenLayout(t, 0xaa, 1, 30)
	bad.Neighbors = []uint32{3, 0, 4}
	r, _ := pow.New(pow.Config{})
	if _, e := composed.NewPoW(composed.Config{Network: "x", GenesisTime: neighborGenesis, Shard: bad}, outboundCounter{counterModel{testprotocol.New("x")}}, r, r); e == nil {
		t.Fatal("accepted a misordered layout")
	}
}
