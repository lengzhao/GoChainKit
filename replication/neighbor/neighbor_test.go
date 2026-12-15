package neighbor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	storagecap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
)

// fakeHeader is the test header encoding; Sig and Cert stand in for the
// proposer signature and the finality certificate.
type fakeHeader struct {
	Shard     uint32            `json:"shard"`
	Height    uint64            `json:"height"`
	Parent    []byte            `json:"parent"`
	View      uint64            `json:"view"`
	Justified uint64            `json:"justified"`
	Fin       uint64            `json:"fin"`
	FinID     []byte            `json:"finID"`
	Cert      []byte            `json:"cert"`
	Out       map[uint32][]byte `json:"out"`
	Salt      string            `json:"salt"`
	Signer    string            `json:"signer,omitempty"`
	Refs      map[uint32][]byte `json:"refs,omitempty"`
	Epoch     uint32            `json:"epoch,omitempty"`
	Sig       []byte            `json:"sig"`
}

func (f fakeHeader) sign() []byte {
	f.Sig = nil
	b, _ := json.Marshal(f)
	s := sha256.Sum256(append([]byte("key"), b...))
	return s[:]
}

func certFor(id []byte) []byte {
	s := sha256.Sum256(append([]byte("cert"), id...))
	return s[:]
}

func id(raw []byte) core.ID { s := sha256.Sum256(raw); return core.ID(s[:]) }

type fakeVerifier struct{ genesis map[uint32][]byte }

func (v fakeVerifier) decode(shard uint32, raw []byte) (fakeHeader, error) {
	var f fakeHeader
	if e := json.Unmarshal(raw, &f); e != nil || f.Shard != shard {
		return f, fmt.Errorf("not a header of shard %d", shard)
	}
	return f, nil
}

func (v fakeVerifier) header(f fakeHeader, raw []byte) Header {
	h := Header{Shard: f.Shard, ID: id(raw), Parent: core.ID(f.Parent), Height: f.Height,
		Score: Score{Justified: f.Justified, View: f.View, Height: f.Height}, Finalized: f.Fin, FinalizedID: core.ID(f.FinID), Out: f.Out, Raw: raw,
		Signer: core.ID(f.Signer), Epoch: f.Epoch}
	if len(f.Refs) > 0 {
		h.Refs = map[uint32]core.ID{}
		for k, v := range f.Refs {
			h.Refs[k] = core.ID(v)
		}
	}
	return h
}

func (v fakeVerifier) Genesis(shard uint32) (Header, error) {
	raw := v.genesis[shard]
	f, e := v.decode(shard, raw)
	if e != nil {
		return Header{}, e
	}
	return v.header(f, raw), nil
}

func (v fakeVerifier) Link(shard uint32, raw []byte) (core.ID, core.ID, error) {
	f, e := v.decode(shard, raw)
	return id(raw), core.ID(f.Parent), e
}

func (v fakeVerifier) Verify(_ context.Context, shard uint32, raw []byte, parent Header) (Header, error) {
	f, e := v.decode(shard, raw)
	if e != nil {
		return Header{}, e
	}
	if !bytes.Equal(f.Sig, f.sign()) {
		return Header{}, fmt.Errorf("bad proposer signature")
	}
	if f.Height != parent.Height+1 || core.ID(f.Parent) != parent.ID {
		return Header{}, fmt.Errorf("bad parent link")
	}
	if len(f.FinID) > 0 && !bytes.Equal(f.Cert, certFor(f.FinID)) {
		return Header{}, fmt.Errorf("bad finality certificate")
	}
	return v.header(f, raw), nil
}

func outRoot(shard uint32, height uint64, hop uint32, items [][]byte) []byte {
	h := sha256.New()
	h.Write([]byte("out"))
	h.Write(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, shard), hop), height))
	h.Write(encodeList(items))
	return h.Sum(nil)
}

func (v fakeVerifier) OutRoot(h Header, hop uint32, items [][]byte) ([]byte, error) {
	for _, it := range items {
		if len(it) == 0 || it[0] == 'X' {
			return nil, fmt.Errorf("invalid envelope")
		}
	}
	return outRoot(h.Shard, h.Height, hop, items), nil
}

// fakeChain is one shard's ledger as a node would serve it.
type fakeChain struct {
	mu     sync.Mutex
	shard  uint32
	raws   map[core.ID][]byte
	canon  []core.ID
	lists  map[core.ID]map[uint32][][]byte
	byHash map[core.ID]fakeHeader
}

func newFakeChain(shard uint32) (*fakeChain, []byte) {
	// Genesis commits the empty list on every edge (protocol.md D3).
	g := fakeHeader{Shard: shard, Out: map[uint32][]byte{}}
	for hop := uint32(0); hop < 3; hop++ {
		if hop != shard {
			g.Out[hop] = outRoot(shard, 0, hop, nil)
		}
	}
	raw, _ := json.Marshal(g)
	c := &fakeChain{shard: shard, raws: map[core.ID][]byte{}, lists: map[core.ID]map[uint32][][]byte{}, byHash: map[core.ID]fakeHeader{}}
	c.raws[id(raw)], c.byHash[id(raw)], c.lists[id(raw)] = raw, g, map[uint32][][]byte{}
	c.canon = []core.ID{id(raw)}
	return c, raw
}

type blockOpt struct {
	view, justified uint64
	salt            string
	fin             core.ID
	finHeight       uint64
	badCert         bool
	signer          string // block producer (S5x support)
	badSig          bool   // proposer signature does not verify
	canonical       bool
	refs            map[uint32]core.ID
	epoch           uint32
}

// add appends a block on parent with lists toward each hop.
func (c *fakeChain) add(parent core.ID, lists map[uint32][][]byte, o blockOpt) core.ID {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.byHash[parent]
	f := fakeHeader{Shard: c.shard, Height: p.Height + 1, Parent: []byte(parent), View: o.view, Justified: o.justified, Salt: o.salt, Out: map[uint32][]byte{}}
	for hop, items := range lists {
		f.Out[hop] = outRoot(c.shard, f.Height, hop, items)
	}
	if o.fin != "" {
		f.Fin, f.FinID, f.Cert = o.finHeight, []byte(o.fin), certFor([]byte(o.fin))
		if o.badCert {
			f.Cert = []byte("forged")
		}
	}
	f.Signer, f.Epoch = o.signer, o.epoch
	for k, v := range o.refs {
		if f.Refs == nil {
			f.Refs = map[uint32][]byte{}
		}
		f.Refs[k] = []byte(v)
	}
	f.Sig = f.sign()
	if o.badSig {
		f.Sig = []byte("forged")
	}
	raw, _ := json.Marshal(f)
	h := id(raw)
	c.raws[h], c.byHash[h], c.lists[h] = raw, f, lists
	if o.canonical {
		c.canon = append(c.canon[:f.Height], h)
	}
	return h
}

func (c *fakeChain) extend(n int, lists func(height uint64) map[uint32][][]byte) {
	for range n {
		head := c.canon[len(c.canon)-1]
		c.add(head, lists(uint64(len(c.canon))), blockOpt{canonical: true})
	}
}

func (c *fakeChain) Height(_ context.Context, height uint64) (Candidate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := Candidate{Height: height, Head: c.canon[len(c.canon)-1], HeadHeight: uint64(len(c.canon) - 1)}
	if height < uint64(len(c.canon)) {
		out.IDs = []core.ID{c.canon[height]}
	}
	return out, nil
}

func (c *fakeChain) Block(_ context.Context, h core.ID) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, ok := c.raws[h]
	if !ok {
		return nil, storagecap.ErrNotFound
	}
	return raw, nil
}

func (c *fakeChain) Outbox(_ context.Context, h core.ID, hop uint32) ([][]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.byHash[h]
	if !ok {
		return nil, storagecap.ErrNotFound
	}
	if _, has := f.Out[hop]; !has {
		return nil, storagecap.ErrNotFound
	}
	return c.lists[h][hop], nil
}

// node is an in-process Provider over fakeChains with fault hooks.
type node struct {
	name     string
	chains   map[uint32]Serving
	page     int
	down     bool
	mutate   func(p *Page)
	block    func(shard uint32, h core.ID, raw []byte) []byte
	height   func(c *Candidate)
	pageErr  func(index uint32) error
	requests int
	mu       sync.Mutex
}

func (n *node) Name() string { return n.name }

func (n *node) hit() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.requests++
	if n.down {
		return fmt.Errorf("%w: %s down", ErrUnavailable, n.name)
	}
	return nil
}

func (n *node) Height(ctx context.Context, shard uint32, height uint64) (Candidate, error) {
	if e := n.hit(); e != nil {
		return Candidate{}, e
	}
	c, e := n.chains[shard].Height(ctx, height)
	if e == nil && n.height != nil {
		n.height(&c)
	}
	return c, e
}

func (n *node) Block(ctx context.Context, shard uint32, h core.ID) ([]byte, error) {
	if e := n.hit(); e != nil {
		return nil, e
	}
	raw, e := n.chains[shard].Block(ctx, h)
	if n.block != nil {
		if r := n.block(shard, h, raw); r != nil {
			return r, nil
		}
	}
	return raw, e
}

func (n *node) Outbox(ctx context.Context, shard uint32, h core.ID, hop uint32, page uint32) (Page, error) {
	if e := n.hit(); e != nil {
		return Page{}, e
	}
	if n.pageErr != nil {
		if e := n.pageErr(page); e != nil {
			return Page{}, e
		}
	}
	items, e := n.chains[shard].Outbox(ctx, h, hop)
	if e != nil {
		return Page{}, e
	}
	size := max(n.page, 1)
	pages := max(1, (len(items)+size-1)/size)
	if int(page) >= pages {
		return Page{}, storagecap.ErrNotFound
	}
	lo := int(page) * size
	p := Page{Block: h, NextHop: hop, Index: page, Pages: uint32(pages), Count: uint32(len(items)), Items: append([][]byte{}, items[lo:min(lo+size, len(items))]...)}
	if n.mutate != nil {
		n.mutate(&p)
	}
	return p, nil
}

const self, nbr = uint32(1), uint32(0)

// fixture: neighbor shard 0 feeding self shard 1, K=3.
type fixture struct {
	a   *fakeChain
	v   fakeVerifier
	cfg Config
}

func msgs(height uint64) map[uint32][][]byte {
	if height%2 == 0 {
		return map[uint32][][]byte{self: {}} // empty list, still committed
	}
	return map[uint32][][]byte{self: {[]byte(fmt.Sprintf("m%d-a", height)), []byte(fmt.Sprintf("m%d-b", height)), []byte(fmt.Sprintf("m%d-c", height))}}
}

func newFixture(height int) *fixture {
	a, g := newFakeChain(nbr)
	a.extend(height, msgs)
	return &fixture{a: a, v: fakeVerifier{genesis: map[uint32][]byte{nbr: g}}, cfg: Config{Self: self, Delay: 3, Neighbors: []Peer{{Shard: nbr}}, Timeout: time.Second, Interval: time.Millisecond}}
}

func (f *fixture) honest(name string) *node {
	return &node{name: name, chains: map[uint32]Serving{nbr: f.a}, page: 2}
}

func (f *fixture) sync(t *testing.T, db storagecap.Database, providers ...Provider) *Sync {
	t.Helper()
	st, e := NewStore(context.Background(), db)
	if e != nil {
		t.Fatal(e)
	}
	s, e := New(context.Background(), f.cfg, f.v, st, providers...)
	if e != nil {
		t.Fatal(e)
	}
	return s
}

func TestInputsEmptyAndFullLists(t *testing.T) {
	f := newFixture(6)
	s := f.sync(t, nil, f.honest("a"))
	ctx := context.Background()
	for slot := uint64(0); slot < 3; slot++ {
		in, e := s.Inputs(ctx, slot)
		if e != nil || len(in) != 0 {
			t.Fatalf("slot %d before K: %v %v", slot, in, e)
		}
	}
	in, e := s.Inputs(ctx, 3) // references genesis
	if e != nil || len(in) != 1 || in[0].Block != f.a.canon[0] || len(in[0].Items) != 0 {
		t.Fatalf("slot K: %+v %v", in, e)
	}
	in, e = s.Inputs(ctx, 4) // A1: three messages over two pages
	if e != nil || in[0].Block != f.a.canon[1] || len(in[0].Items) != 3 || string(in[0].Items[2]) != "m1-c" {
		t.Fatalf("slot 4: %+v %v", in, e)
	}
	in, e = s.Inputs(ctx, 5) // A2: committed empty list
	if e != nil || in[0].Block != f.a.canon[2] || len(in[0].Items) != 0 {
		t.Fatalf("slot 5: %+v %v", in, e)
	}
}

func TestTamperedListsAreProviderFaults(t *testing.T) {
	cases := map[string]func(p *Page){
		"modify":    func(p *Page) { p.Items[0] = []byte("m1-z") },
		"delete":    func(p *Page) { p.Items = p.Items[:len(p.Items)-1]; p.Count-- },
		"duplicate": func(p *Page) { p.Items = append(p.Items, p.Items[0]); p.Count++ },
		"reorder": func(p *Page) {
			if len(p.Items) > 1 {
				p.Items[0], p.Items[1] = p.Items[1], p.Items[0]
			}
		},
		"invalid envelope": func(p *Page) { p.Items[0] = []byte("Xbad") },
		"wrong direction":  func(p *Page) { p.NextHop = 2 },
		"fake empty":       func(p *Page) { p.Items, p.Count, p.Pages = nil, 0, 1 },
		"page out of place": func(p *Page) {
			p.Index = 1 - p.Index
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(4)
			bad := f.honest("bad")
			bad.mutate = mutate
			// Only the bad provider: never accepted, reported as unavailable.
			s := f.sync(t, nil, bad)
			if _, e := s.Inputs(context.Background(), 4); !errors.Is(e, ErrUnavailable) {
				t.Fatalf("tampered list accepted or misreported: %v", e)
			}
			if s.Stats().ProviderFaults["bad"] == 0 {
				t.Fatal("fault not recorded")
			}
			// With an honest second source the slot completes.
			s = f.sync(t, nil, bad, f.honest("good"))
			in, e := s.Inputs(context.Background(), 4)
			if e != nil || len(in[0].Items) != 3 || string(in[0].Items[0]) != "m1-a" {
				t.Fatalf("switch source: %+v %v", in, e)
			}
		})
	}
}

func TestMixedForkPagesRejected(t *testing.T) {
	f := newFixture(1)
	a1 := f.a.canon[1]
	// A competing A1' carrying a different list of the same length.
	fork := f.a.add(f.a.canon[0], map[uint32][][]byte{self: {[]byte("f-a"), []byte("f-b"), []byte("f-c")}}, blockOpt{salt: "fork"})
	forkItems := f.a.lists[fork][self]
	t.Run("page labelled with the fork", func(t *testing.T) {
		bad := f.honest("bad")
		bad.mutate = func(p *Page) {
			if p.Index == 1 {
				p.Block = fork
			}
		}
		s := f.sync(t, nil, bad)
		if _, e := s.List(context.Background(), nbr, a1); !errors.Is(e, ErrUnavailable) || s.Stats().Faults == 0 {
			t.Fatalf("mixed page accepted: %v", e)
		}
	})
	t.Run("fork items under the right label", func(t *testing.T) {
		bad := f.honest("bad")
		bad.mutate = func(p *Page) {
			if p.Block == a1 && p.Index == 1 {
				p.Items = forkItems[2:]
			}
		}
		s := f.sync(t, nil, bad)
		if _, e := s.List(context.Background(), nbr, a1); !errors.Is(e, ErrUnavailable) || s.Stats().Faults == 0 {
			t.Fatalf("mixed fork items accepted: %v", e)
		}
	})
}

func TestForgedCanonicalHeaderSwitchesSource(t *testing.T) {
	f := newFixture(4)
	liar := f.honest("liar")
	forged := fakeHeader{Shard: nbr, Height: 1, Parent: []byte(f.a.canon[0]), Out: map[uint32][]byte{self: outRoot(nbr, 1, self, nil)}, Sig: []byte("not a signature")}
	forgedRaw, _ := json.Marshal(forged)
	liar.height = func(c *Candidate) { c.IDs = []core.ID{id(forgedRaw)} }
	liar.block = func(_ uint32, h core.ID, raw []byte) []byte {
		if h == id(forgedRaw) {
			return forgedRaw
		}
		return raw
	}
	s := f.sync(t, nil, liar, f.honest("good"))
	in, e := s.Inputs(context.Background(), 4)
	if e != nil || in[0].Block != f.a.canon[1] {
		t.Fatalf("forged canonical header: %+v %v", in, e)
	}
	if s.Stats().ProviderFaults["liar"] == 0 {
		t.Fatalf("liar not demoted: %+v", s.Stats())
	}
	if _, ok := s.header(nbr, id(forgedRaw)); ok {
		t.Fatal("forged header stored")
	}
	// A block served under the wrong hash is a fault as well.
	swap := f.honest("swap")
	swap.block = func(_ uint32, h core.ID, raw []byte) []byte { return f.a.raws[f.a.canon[2]] }
	s = f.sync(t, nil, swap)
	if _, e := s.Header(context.Background(), nbr, f.a.canon[1]); !errors.Is(e, ErrUnavailable) || s.Stats().Faults == 0 {
		t.Fatalf("swapped block: %v", e)
	}
}

func TestTimeoutAndMissingPageWaitThenRetry(t *testing.T) {
	f := newFixture(4)
	flaky := f.honest("flaky")
	var mu sync.Mutex
	failing := true
	flaky.pageErr = func(i uint32) error {
		mu.Lock()
		defer mu.Unlock()
		if failing && i == 1 {
			return fmt.Errorf("%w: page 1 timed out", ErrUnavailable)
		}
		return nil
	}
	s := f.sync(t, nil, flaky)
	if _, e := s.Inputs(context.Background(), 4); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("missing page must be unavailable, got %v", e)
	}
	if s.Stats().Faults != 0 {
		t.Fatal("a missing page is not the provider lying")
	}
	// A provider that hangs past the per-request timeout is unavailable too.
	slow := &slowProvider{node: f.honest("slow")}
	s2 := f.sync(t, nil, slow)
	s2.c.Timeout = 20 * time.Millisecond
	if _, e := s2.Inputs(context.Background(), 4); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("timeout must be unavailable, got %v", e)
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		failing = false
		mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in, e := s.Wait(ctx, 4)
	if e != nil || len(in[0].Items) != 3 {
		t.Fatalf("wait: %+v %v", in, e)
	}
	if st := s.Stats(); st.Waits != 1 || st.WaitTime <= 0 {
		t.Fatalf("wait stats: %+v", st)
	}
	// Wait gives up with ErrUnavailable when the context ends, never empty.
	f.a.extend(0, msgs)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	if in, e := s.Wait(ctx2, 9); !errors.Is(e, ErrUnavailable) || in != nil {
		t.Fatalf("wait beyond the neighbor head: %v %v", in, e)
	}
}

type slowProvider struct{ *node }

func (p *slowProvider) Height(ctx context.Context, shard uint32, h uint64) (Candidate, error) {
	<-ctx.Done()
	return Candidate{}, ctx.Err()
}

func TestArchiveReplayOffline(t *testing.T) {
	f := newFixture(6)
	db := openBolt(t)
	s := f.sync(t, db, f.honest("a"))
	ctx := context.Background()
	want := map[uint64][]Input{}
	for slot := uint64(3); slot <= 9; slot++ {
		in, e := s.Inputs(ctx, slot)
		if e != nil {
			t.Fatal(e)
		}
		want[slot] = in
	}
	// Network gone, process restarted: everything already fetched replays.
	off := f.sync(t, db)
	for slot, in := range want {
		got, e := off.Inputs(ctx, slot)
		if e != nil || fmt.Sprint(got) != fmt.Sprint(in) {
			t.Fatalf("offline slot %d: %v %v", slot, got, e)
		}
	}
	if st := off.Stats(); st.Misses != 0 || st.Hits == 0 {
		t.Fatalf("offline replay fetched: %+v", st)
	}
	if _, e := off.Inputs(ctx, 10); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("data never fetched must stay unavailable: %v", e)
	}
	// A tampered archive entry is re-checked against the header and refetched.
	k := listKey{nbr, f.a.canon[1], self}
	if e := db.Update(ctx, func(w storagecap.Writer) error {
		return w.Put(nsLists, listDBKey(k), encodeList([][]byte{[]byte("evil")}))
	}); e != nil {
		t.Fatal(e)
	}
	again := f.sync(t, db, f.honest("a"))
	items, e := again.List(ctx, nbr, f.a.canon[1])
	if e != nil || len(items) != 3 || again.Stats().Misses != 1 {
		t.Fatalf("tampered archive: %v %v %+v", items, e, again.Stats())
	}
}

func TestCacheHitAndPrefetch(t *testing.T) {
	f := newFixture(5)
	p := f.honest("a")
	s := f.sync(t, nil, p)
	ctx := context.Background()
	if e := s.Prefetch(ctx); e != nil {
		t.Fatal(e)
	}
	if h, _ := s.Head(nbr); h.ID != f.a.canon[5] {
		t.Fatalf("prefetch head %d", h.Height)
	}
	before := p.requests
	for slot := uint64(3); slot <= 8; slot++ {
		if _, e := s.Inputs(ctx, slot); e != nil {
			t.Fatal(e)
		}
	}
	if p.requests != before {
		t.Fatalf("prefetched slots hit the network %d times", p.requests-before)
	}
	st := s.Stats()
	if st.Hits != 6 || st.Misses != 6 { // genesis..A5 once each
		t.Fatalf("stats %+v", st)
	}
}

func TestReorgInvalidatesCanonicalMapping(t *testing.T) {
	f := newFixture(3)
	s := f.sync(t, nil, f.honest("a"))
	ctx := context.Background()
	old, e := s.Inputs(ctx, 5) // A2
	if e != nil || old[0].Block != f.a.canon[2] {
		t.Fatal(e)
	}
	oldA1 := f.a.canon[1]
	if e := s.Prefetch(ctx); e != nil {
		t.Fatal(e)
	}
	// A reorganizes from height 1 onto a higher-view branch (a timeout
	// rebuild) whose A2' carries a different, non-empty list.
	b1 := f.a.add(f.a.canon[0], msgs(1), blockOpt{view: 1, salt: "b", canonical: true})
	b2 := f.a.add(b1, map[uint32][][]byte{self: {[]byte("new")}}, blockOpt{view: 1, canonical: true})
	if e := s.Prefetch(ctx); e != nil {
		t.Fatal(e)
	}
	if h, _ := s.Head(nbr); h.ID != b2 {
		t.Fatalf("head did not move to the rebuilt branch: %d", h.Height)
	}
	in, e := s.Inputs(ctx, 5)
	if e != nil || in[0].Block != b2 || len(in[0].Items) != 1 || string(in[0].Items[0]) != "new" {
		t.Fatalf("after reorg: %+v %v", in, e)
	}
	if e := s.VerifyReference(ctx, nbr, 2, old[0].Block, ""); !errors.Is(e, ErrNotCanonical) || !errors.Is(e, ErrUnavailable) || !errors.Is(e, chaincap.ErrDependency) {
		t.Fatalf("old reference still canonical, or judged before the view settles: %v", e)
	}
	// A chain whose previous reference was replaced waits for its own
	// rollback instead of judging the next reference invalid: building on
	// it must not stop the node (07: members exited on this).
	if e := s.VerifyReference(ctx, nbr, 2, b2, oldA1); !errors.Is(e, shardcap.ErrDiverged) {
		t.Fatalf("stale previous reference: %v", e)
	}
	// Linked rollback locates the change by hash: A2's branch left the
	// canonical chain at A1 (slot 1), A2' is canonical, A1 below it too.
	if slot, forked, e := s.Fork(ctx, nbr, old[0].Block); e != nil || !forked || slot != 1 {
		t.Fatalf("fork of old A2: %d %v %v", slot, forked, e)
	}
	for _, id := range []core.ID{b2, f.a.canon[0]} {
		if _, forked, e := s.Fork(ctx, nbr, id); e != nil || forked {
			t.Fatalf("canonical %x reported forked: %v", id, e)
		}
	}
	if s.Stats().Reorgs != 1 {
		t.Fatalf("reorgs %+v", s.Stats())
	}
	// Old content stays addressable by hash (needed for rollback), but only
	// through its own hash.
	if items, e := s.List(ctx, nbr, old[0].Block); e != nil || len(items) != 0 {
		t.Fatalf("old list by hash: %v %v", items, e)
	}
}

func TestReferenceContinuity(t *testing.T) {
	f := newFixture(3)
	fork := f.a.add(f.a.canon[1], msgs(2), blockOpt{salt: "side"})
	s := f.sync(t, nil, f.honest("a"))
	ctx := context.Background()
	if e := s.VerifyReference(ctx, nbr, 2, f.a.canon[2], f.a.canon[1]); e != nil {
		t.Fatal(e)
	}
	// CV-18: a reference whose parent is not the previous reference.
	if e := s.VerifyReference(ctx, nbr, 3, f.a.canon[3], f.a.canon[1]); e == nil {
		t.Fatal("broken continuity accepted")
	}
	if e := s.VerifyReference(ctx, nbr, 3, f.a.canon[2], f.a.canon[1]); e == nil {
		t.Fatal("wrong slot accepted")
	}
	if e := s.VerifyReference(ctx, nbr, 2, fork, f.a.canon[1]); !errors.Is(e, ErrNotCanonical) {
		t.Fatalf("side block: %v", e)
	}
}

func TestFinalityEvidence(t *testing.T) {
	ctx := context.Background()
	t.Run("checkpoint covers ancestors", func(t *testing.T) {
		f := newFixture(3)
		f.a.add(f.a.canon[3], msgs(4), blockOpt{justified: 3, fin: f.a.canon[2], finHeight: 2, canonical: true})
		s := f.sync(t, nil, f.honest("a"))
		if e := s.Prefetch(ctx); e != nil {
			t.Fatal(e)
		}
		if !fin(s, f.a.canon[1]) || !fin(s, f.a.canon[2]) || fin(s, f.a.canon[3]) {
			t.Fatal("finality evidence wrong")
		}
	})
	t.Run("CV-19 forged certificate", func(t *testing.T) {
		f := newFixture(3)
		f.a.add(f.a.canon[3], msgs(4), blockOpt{fin: f.a.canon[3], finHeight: 3, badCert: true, canonical: true})
		s := f.sync(t, nil, f.honest("a"))
		_ = s.Prefetch(ctx)
		if fin(s, f.a.canon[3]) || s.Stats().Faults == 0 {
			t.Fatal("forged finality accepted")
		}
		if h, _ := s.Head(nbr); h.Height != 3 {
			t.Fatalf("head %d", h.Height)
		}
	})
	t.Run("canonical never leaves the checkpoint", func(t *testing.T) {
		f := newFixture(2)
		f.a.add(f.a.canon[2], msgs(3), blockOpt{justified: 2, fin: f.a.canon[2], finHeight: 2, canonical: true})
		s := f.sync(t, nil, f.honest("a"))
		_ = s.Prefetch(ctx)
		// A higher-view side branch from height 1 cannot replace finalized A2.
		side := f.a.add(f.a.canon[1], msgs(2), blockOpt{view: 9, salt: "side"})
		if _, e := s.Header(ctx, nbr, side); e != nil {
			t.Fatal(e)
		}
		if id, _ := s.Reference(ctx, nbr, 2); id != f.a.canon[2] {
			t.Fatal("canonical chain dropped a finalized block")
		}
		// A reference to it is permanently invalid, not a wait.
		if e := s.VerifyReference(ctx, nbr, 2, side, f.a.canon[1]); !errors.Is(e, ErrNotCanonical) || errors.Is(e, ErrUnavailable) || !errors.Is(e, chaincap.ErrDependency) {
			t.Fatalf("reference conflicting with finality: %v", e)
		}
	})
	t.Run("CV-20 conflicting finality halts", func(t *testing.T) {
		f := newFixture(2)
		f.a.add(f.a.canon[2], msgs(3), blockOpt{fin: f.a.canon[2], finHeight: 2, canonical: true})
		side := f.a.add(f.a.canon[1], msgs(2), blockOpt{salt: "side"})
		sideTip := f.a.add(side, msgs(3), blockOpt{fin: side, finHeight: 2})
		s := f.sync(t, nil, f.honest("a"))
		_ = s.Prefetch(ctx)
		if _, e := s.Header(ctx, nbr, sideTip); !errors.Is(e, ErrSafetyHalt) {
			t.Fatalf("conflict not detected: %v", e)
		}
		if _, e := s.Inputs(ctx, 5); !errors.Is(e, ErrSafetyHalt) {
			t.Fatalf("dependents must halt: %v", e)
		}
		if e := s.Run(ctx); !errors.Is(e, ErrSafetyHalt) {
			t.Fatalf("run continues after a halt: %v", e)
		}
	})
}

// CV-20 isolation alert: the evidence of a SafetyHalt names both
// conflicting headers, stops everything that would let this shard vote on or
// rebuild over the neighbor, is written to the evidence file while the node
// stays up, and survives a restart from the archive.
func TestSafetyHaltEvidence(t *testing.T) {
	ctx := context.Background()
	f := newFixture(2)
	tip := f.a.add(f.a.canon[2], msgs(3), blockOpt{fin: f.a.canon[2], finHeight: 2, canonical: true})
	side := f.a.add(f.a.canon[1], msgs(2), blockOpt{salt: "side"})
	sideTip := f.a.add(side, msgs(3), blockOpt{fin: side, finHeight: 2})
	path := filepath.Join(t.TempDir(), "neighbor.db")
	db, e := testbackend.Bolt(t, path).Open(ctx)
	if e != nil {
		t.Fatal(e)
	}
	s := f.sync(t, db, f.honest("a"))
	_ = s.Prefetch(ctx)
	if _, e := s.Header(ctx, nbr, sideTip); !errors.Is(e, ErrSafetyHalt) {
		t.Fatalf("conflict not detected: %v", e)
	}
	halts := s.Halts()
	if len(halts) != 1 || halts[0].Shard != nbr {
		t.Fatalf("halts %+v", halts)
	}
	ids := map[core.ID]bool{}
	for _, raw := range [][]byte{halts[0].A, halts[0].B} {
		id, _, e := f.v.Link(nbr, raw)
		if e != nil {
			t.Fatal(e)
		}
		ids[id] = true
	}
	if !ids[tip] || !ids[sideTip] {
		t.Fatal("evidence does not name both finalizing headers")
	}
	if ok, e := s.Finalized(ctx, nbr, f.a.canon[1]); ok || !errors.Is(e, ErrSafetyHalt) {
		t.Fatalf("votes not stopped: %v %v", ok, e)
	}
	if _, _, e := s.Fork(ctx, nbr, f.a.canon[1]); !errors.Is(e, ErrSafetyHalt) {
		t.Fatalf("rollback not stopped: %v", e)
	}
	file := filepath.Join(t.TempDir(), "halt.jsonl")
	svc := &Service{sync: s, started: make(chan struct{}), evidence: file}
	close(svc.started)
	rctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if e := svc.Run(rctx); e != nil {
		t.Fatalf("service stopped the node: %v", e)
	}
	raw, e := os.ReadFile(file)
	if e != nil {
		t.Fatal(e)
	}
	var got Halt
	if e := json.Unmarshal(bytes.TrimSpace(raw), &got); e != nil || got.Shard != nbr || !bytes.Equal(got.B, halts[0].B) {
		t.Fatalf("evidence file %q: %v", raw, e)
	}
	if e := db.Close(); e != nil {
		t.Fatal(e)
	}
	db, e = testbackend.Bolt(t, path).Open(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if again := f.sync(t, db).Halts(); len(again) != 1 {
		t.Fatalf("restart forgot the halt: %+v", again)
	}
}

func TestNeighborStallBoundsProgress(t *testing.T) {
	// CV-21 with K=3: A stops at height 4, so B can build up to slot 7 and
	// waits at slot 8; once A resumes, B catches up slot by slot.
	f := newFixture(4)
	s := f.sync(t, nil, f.honest("a"))
	ctx := context.Background()
	for slot := uint64(0); slot <= 7; slot++ {
		if _, e := s.Inputs(ctx, slot); e != nil {
			t.Fatalf("slot %d: %v", slot, e)
		}
	}
	if _, e := s.Inputs(ctx, 8); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("slot 8 must wait: %v", e)
	}
	f.a.extend(2, msgs)
	for slot := uint64(8); slot <= 9; slot++ {
		if _, e := s.Inputs(ctx, slot); e != nil {
			t.Fatalf("catch-up slot %d: %v", slot, e)
		}
	}
}

func TestActivationOffsets(t *testing.T) {
	// A neighbor activated at global slot 10: the edge references from
	// slot 13 on, starting with its genesis.
	f := newFixture(2)
	f.cfg.Neighbors = []Peer{{Shard: nbr, Activation: 10}}
	s := f.sync(t, nil, f.honest("a"))
	ctx := context.Background()
	for _, slot := range []uint64{3, 10, 12} {
		if in, e := s.Inputs(ctx, slot); e != nil || len(in) != 0 {
			t.Fatalf("slot %d: %v %v", slot, in, e)
		}
	}
	in, e := s.Inputs(ctx, 13)
	if e != nil || in[0].Block != f.a.canon[0] || in[0].Slot != 10 {
		t.Fatalf("slot 13: %+v %v", in, e)
	}
	if in, e = s.Inputs(ctx, 14); e != nil || in[0].Block != f.a.canon[1] {
		t.Fatalf("slot 14: %+v %v", in, e)
	}
}

func TestArchiveServesCatchingUpNodes(t *testing.T) {
	f := newFixture(4)
	ctx := context.Background()
	b := f.sync(t, nil, f.honest("a"))
	if e := b.Prefetch(ctx); e != nil {
		t.Fatal(e)
	}
	srv, e := b.Serving(nbr)
	if e != nil {
		t.Fatal(e)
	}
	mirror := &node{name: "archive", chains: map[uint32]Serving{nbr: srv}, page: 1}
	down := f.honest("source")
	down.down = true
	c := f.sync(t, nil, down, mirror)
	for slot := uint64(3); slot <= 7; slot++ {
		if _, e := c.Inputs(ctx, slot); e != nil {
			t.Fatalf("slot %d from archive: %v", slot, e)
		}
	}
}

func TestConfigValidation(t *testing.T) {
	f := newFixture(0)
	st, _ := NewStore(context.Background(), nil)
	for name, c := range map[string]Config{
		"zero delay": {Self: 1, Neighbors: []Peer{{Shard: 0}}},
		"self":       {Self: 1, Delay: 3, Neighbors: []Peer{{Shard: 1}}},
		"duplicate":  {Self: 1, Delay: 3, Neighbors: []Peer{{Shard: 0}, {Shard: 0}}},
		"unknown":    {Self: 1, Delay: 3, Neighbors: []Peer{{Shard: 5}}},
	} {
		if _, e := New(context.Background(), c, f.v, st); e == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, e := New(context.Background(), f.cfg, nil, st); e == nil {
		t.Fatal("nil verifier accepted")
	}
}

// fin is Finalized without context or error, failing on neither.
func fin(s *Sync, id core.ID) bool {
	ok, e := s.Finalized(context.Background(), nbr, id)
	return ok && e == nil
}

// S5x signer support: only distinct signers of verified blocks on the
// canonical chain from the block up to the head count. A repeated signer
// counts once, a fork's signers are never combined with the canonical
// branch, and a header whose signature does not verify never counts.
func TestSupportCountsDistinctVerifiedCanonicalSigners(t *testing.T) {
	ctx := context.Background()
	a, g := newFakeChain(nbr)
	f := &fixture{a: a, v: fakeVerifier{genesis: map[uint32][]byte{nbr: g}}, cfg: Config{Self: self, Delay: 3, Neighbors: []Peer{{Shard: nbr}}, Timeout: time.Second, Interval: time.Millisecond}}
	b1 := a.add(a.canon[0], msgs(1), blockOpt{signer: "m1", canonical: true})
	b2 := a.add(b1, msgs(2), blockOpt{signer: "m1", view: 1, canonical: true}) // same signer again
	b3 := a.add(b2, msgs(3), blockOpt{signer: "m2", view: 1, canonical: true})
	// A fork from b1 signed by two other members.
	x2 := a.add(b1, msgs(2), blockOpt{signer: "m3", salt: "fork"})
	x3 := a.add(x2, msgs(3), blockOpt{signer: "m4", salt: "fork"})
	s := f.sync(t, nil, f.honest("a"))
	if e := s.Prefetch(ctx); e != nil {
		t.Fatal(e)
	}
	for _, id := range []core.ID{x2, x3} {
		if _, e := s.Header(ctx, nbr, id); e != nil {
			t.Fatal(e)
		}
	}
	count := func(id core.ID, need int) bool {
		ok, e := s.Supported(ctx, nbr, id, need)
		if e != nil {
			t.Fatal(e)
		}
		return ok
	}
	if !count(b1, 2) || count(b1, 3) {
		t.Fatal("b1: m1 twice and m2 must count as 2 signers")
	}
	if count(b1, 4) {
		t.Fatal("fork signers m3/m4 combined with the canonical branch")
	}
	if count(x2, 1) {
		t.Fatal("a non-canonical block has support")
	}
	// A block whose signature does not verify is rejected and never counts.
	forged := a.add(b3, msgs(4), blockOpt{signer: "m5", view: 1, badSig: true, canonical: true})
	_ = s.Prefetch(ctx)
	if _, e := s.Header(ctx, nbr, forged); e == nil {
		t.Fatal("forged header accepted")
	}
	if count(b1, 3) {
		t.Fatal("an unverified header's signer counted")
	}
	_ = b3
}
