package neighbor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// ErrNotCanonical reports a reference to a verified neighbor block that the
// local view of that neighbor does not select. It is revocable: a later
// neighbor reorg can make the block canonical again (consensus.md §4). It
// is a chain.ErrDependency: a block holding such a reference is intact local
// data that linked rollback removes, never a local failure that stops the
// node (a producer whose own block races a neighbor reorg retries).
var ErrNotCanonical = fmt.Errorf("neighbor block is not canonical: %w", chaincap.ErrDependency)

// Candidate answers a height query: block IDs the provider has at Height (its
// canonical one first, none above its head) and its head. It only guides
// discovery.
type Candidate struct {
	Height     uint64
	IDs        []core.ID
	Head       core.ID
	HeadHeight uint64
	Finalized  uint64
}

// Page is one page of the list block Block sends to NextHop. Every page of a
// list repeats Block, NextHop, Pages and Count; Index runs 0..Pages−1.
type Page struct {
	Block   core.ID
	NextHop uint32
	Index   uint32
	Pages   uint32
	Count   uint32
	Items   [][]byte
}

// Provider is one remote (or archive) source of neighbor data. Errors other
// than ErrProvider are treated as unavailability of that provider.
type Provider interface {
	Name() string
	Height(ctx context.Context, shard uint32, height uint64) (Candidate, error)
	Block(ctx context.Context, shard uint32, id core.ID) ([]byte, error)
	Outbox(ctx context.Context, shard uint32, id core.ID, nextHop uint32, page uint32) (Page, error)
}

// Peer is one neighbor of Self and the global slot it was activated at.
type Peer struct {
	Shard      uint32 `json:"shard"`
	Activation uint64 `json:"activation"`
}

// Dependency names a shard two hops away whose verified headers are kept as
// dependency evidence for the choice of neighbor Via (S5.6 experiment): Via
// serves them from its own neighbor archive. The verifier must know Shard.
type Dependency struct {
	Shard uint32 `json:"shard"`
	Via   uint32 `json:"via"`
}

// Config bounds what one Sync fetches and trusts.
type Config struct {
	Self           uint32
	SelfActivation uint64
	Delay          uint64 // K, in global slots
	Neighbors      []Peer
	// Dependencies is empty by default: the neighbor choice is the plain
	// score. With an entry, a branch of Via that references a block of
	// Shard which Shard's verified chain does not select is excluded above
	// Via's finality checkpoint, so Via's shorter rebuilt branch is
	// followed once, and only once, that evidence is verified.
	Dependencies  []Dependency
	Timeout       time.Duration // per request; default 3s
	Interval      time.Duration // prefetch period and first retry delay; default 500ms
	MaxPages      uint32        // per list; default 64
	MaxItems      uint32        // per list; default 65536
	MaxAncestry   int           // headers fetched backwards per discovery; default 512
	Batch         int           // heights per prefetch round and peer; default 64
	MaxCandidates int           // IDs tried per height answer; default 4
}

func (c *Config) defaults() error {
	if c.Delay == 0 {
		return fmt.Errorf("neighbor sync: delay must be positive")
	}
	seen := map[uint32]bool{}
	for _, p := range c.Neighbors {
		if p.Shard == c.Self || seen[p.Shard] {
			return fmt.Errorf("neighbor sync: invalid neighbor %d", p.Shard)
		}
		seen[p.Shard] = true
	}
	slices.SortFunc(c.Neighbors, func(a, b Peer) int { return int(int64(a.Shard) - int64(b.Shard)) })
	for _, d := range c.Dependencies {
		if d.Shard == c.Self || seen[d.Shard] || !seen[d.Via] {
			return fmt.Errorf("neighbor sync: invalid dependency %d via %d", d.Shard, d.Via)
		}
	}
	deps := map[uint32]bool{}
	for _, d := range c.Dependencies {
		if deps[d.Shard] {
			return fmt.Errorf("neighbor sync: dependency %d listed twice", d.Shard)
		}
		deps[d.Shard] = true
	}
	if c.Timeout <= 0 {
		c.Timeout = 3 * time.Second
	}
	if c.Interval <= 0 {
		c.Interval = 500 * time.Millisecond
	}
	if c.MaxPages == 0 {
		c.MaxPages = 64
	}
	if c.MaxItems == 0 {
		c.MaxItems = 1 << 16
	}
	if c.MaxAncestry <= 0 {
		c.MaxAncestry = 512
	}
	if c.Batch <= 0 {
		c.Batch = 64
	}
	if c.MaxCandidates <= 0 {
		c.MaxCandidates = 4
	}
	return nil
}

// Stats are prefetch and source counters.
type Stats struct {
	Hits, Misses uint64 // list reads served from cache/archive vs fetched
	Faults       uint64 // responses dropped as provider errors
	Unavailable  uint64 // reads that found no usable provider
	Reorgs       uint64 // canonical head changes that dropped the old head
	// Invalidations counts neighbor head changes forced by dependency
	// evidence (a dependency chain moved and the neighbor's choice with it).
	Invalidations  uint64
	Waits          uint64 // Wait calls that had to retry
	WaitTime       time.Duration
	ProviderFaults map[string]uint64
}

// Input is one neighbor's contribution to a slot: the referenced block and
// the verified complete list it sends to Self.
type Input struct {
	Shard uint32
	Slot  uint64 // global slot of Block
	Block core.ID
	Items [][]byte
}

// Sync is the node's NeighborSync: it discovers and verifies neighbor
// headers, prefetches the lists sent to Self and answers reference queries
// from local, verified data only.
type Sync struct {
	c      Config
	v      Verifier
	store  *Store
	mu     sync.Mutex
	chains map[uint32]*chain
	peers  map[uint32]Peer
	srcs   []source
	stats  Stats
	local  LocalChain
}

// LocalChain returns the local canonical block at a local height, false
// above the local head.
type LocalChain func(ctx context.Context, height uint64) (core.ID, bool, error)

// SetLocal makes the local chain evidence for every neighbor's choice (S5.6
// experiment; unset by default): above a neighbor's finality checkpoint, a
// header referencing a local block other than the local canonical one at
// that height is dependency invalid, with its descendants. It applies at
// once (a restart re-chooses before the first query) and every prefetch
// round.
func (s *Sync) SetLocal(ctx context.Context, fn LocalChain) error {
	s.mu.Lock()
	s.local = fn
	s.mu.Unlock()
	return s.refreshLocal(ctx)
}

// DependencyConflict is the S5.6 alert that a neighbor's finality
// contradicts the local chain: Header is finalized in the neighbor's
// verified view and references Local's height, where the local canonical
// block is Local, not the reference. Evidence never lowers the neighbor's
// checkpoint, so nothing consistent can be referenced above it: the
// dependent side stops (isolation) and this reports why.
type DependencyConflict struct {
	Shard  uint32
	Header Header
	Local  core.ID
}

// Conflicts returns the current dependency conflicts by neighbor ID.
func (s *Sync) Conflicts() []DependencyConflict {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []DependencyConflict
	for _, p := range s.c.Neighbors {
		if x := s.chains[p.Shard].clash; x != nil {
			out = append(out, *x)
		}
	}
	return out
}

// refreshLocal reads the local canonical blocks every neighbor header above
// its finality checkpoint references and re-chooses with them.
func (s *Sync) refreshLocal(ctx context.Context) error {
	s.mu.Lock()
	fn := s.local
	want := map[uint64]bool{}
	// finals are, per neighbor, its finalized canonical headers referencing
	// self, newest first, down to a bounded depth.
	finals := map[uint32][]Header{}
	if fn != nil {
		for _, p := range s.c.Neighbors {
			c := s.chains[p.Shard]
			c.self, c.refHeight = s.c.Self, s.refHeight(p)
			for _, h := range c.headers {
				if _, ok := h.Refs[s.c.Self]; ok && h.Height > c.final.Height {
					if lh, ok := c.refHeight(h); ok {
						want[lh] = true
					}
				}
			}
			for h := c.final; h.Height > 0 && len(finals[p.Shard]) < s.c.MaxAncestry; h = c.headers[h.Parent] {
				if _, ok := h.Refs[s.c.Self]; ok {
					finals[p.Shard] = append(finals[p.Shard], h)
				}
			}
		}
	}
	s.mu.Unlock()
	if fn == nil {
		return nil
	}
	local := map[uint64]core.ID{}
	read := func(lh uint64) (core.ID, bool, error) {
		if id, ok := local[lh]; ok {
			return id, true, nil
		}
		id, ok, e := fn(ctx, lh)
		if ok && e == nil {
			local[lh] = id
		}
		return id, ok, e
	}
	for lh := range want {
		if _, _, e := read(lh); e != nil {
			return e
		}
	}
	// A finalized header referencing a local block the local chain does
	// not have is a conflict. Mismatches sit at the top of the finalized
	// chain (it was finalized on a branch the local chain left), so the
	// scan stops at the first match.
	clash := map[uint32]*DependencyConflict{}
	for shard, hs := range finals {
		for _, h := range hs {
			lh, _ := s.refHeight(s.peers[shard])(h)
			id, ok, e := read(lh)
			if e != nil {
				return e
			}
			if !ok {
				continue
			}
			if id == h.Refs[s.c.Self] {
				break
			}
			clash[shard] = &DependencyConflict{Shard: shard, Header: h.Clone(), Local: id}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.c.Neighbors {
		c := s.chains[p.Shard]
		c.clash = clash[p.Shard]
		if c.halted != nil {
			continue
		}
		c.local = local
		s.settle(c)
	}
	return nil
}

// settle re-chooses neighbor c and its dependency chains against each other
// until neither moves (bounded): each judges the other's references by its
// current choice. Caller holds s.mu.
func (s *Sync) settle(c *chain) {
	if c.halted != nil || !c.evidenced() {
		return
	}
	old := c.head()
	for range 8 {
		moved := false
		for _, d := range c.deps {
			if d.halted == nil {
				d.valid = nil
				moved = d.rechoose() || moved
			}
		}
		c.valid = nil
		if !c.rechoose() && !moved {
			break
		}
	}
	if !c.descends(c.best, old) {
		s.stats.Reorgs++
		s.stats.Invalidations++
	}
}

// refHeight maps a header of neighbor p to the local height it references:
// its global slot minus K, while the edge references.
func (s *Sync) refHeight(p Peer) func(Header) (uint64, bool) {
	start := max(p.Activation, s.c.SelfActivation)
	return func(h Header) (uint64, bool) {
		slot := h.Height + p.Activation
		if slot < start || slot-start < s.c.Delay || slot-s.c.Delay < s.c.SelfActivation {
			return 0, false
		}
		return slot - s.c.Delay - s.c.SelfActivation, true
	}
}

type source struct {
	p      Provider
	faults uint64
}

// New builds a Sync and replays the archived headers of every neighbor
// through the Verifier, so data fetched before an outage stays usable.
func New(ctx context.Context, c Config, v Verifier, store *Store, providers ...Provider) (*Sync, error) {
	if v == nil || store == nil {
		return nil, fmt.Errorf("neighbor sync: verifier and store required")
	}
	if e := c.defaults(); e != nil {
		return nil, e
	}
	s := &Sync{c: c, v: v, store: store, chains: map[uint32]*chain{}, peers: map[uint32]Peer{}}
	s.stats.ProviderFaults = map[string]uint64{}
	for _, p := range providers {
		s.srcs = append(s.srcs, source{p: p})
	}
	for _, p := range c.Neighbors {
		g, e := v.Genesis(p.Shard)
		if e != nil {
			return nil, e
		}
		if g.Shard != p.Shard || g.Height != 0 || g.ID == "" {
			return nil, fmt.Errorf("neighbor sync: invalid genesis of shard %d", p.Shard)
		}
		s.chains[p.Shard], s.peers[p.Shard] = newChain(g.Clone()), p
		if e := s.replay(ctx, p.Shard); e != nil {
			return nil, e
		}
	}
	for _, d := range c.Dependencies {
		g, e := v.Genesis(d.Shard)
		if e != nil {
			return nil, e
		}
		if g.Shard != d.Shard || g.Height != 0 || g.ID == "" {
			return nil, fmt.Errorf("neighbor sync: invalid genesis of shard %d", d.Shard)
		}
		dc, via := newChain(g.Clone()), s.chains[d.Via]
		// The dependency chain is judged by the neighbor it is served
		// through, as the neighbor is by it: its blocks referencing a
		// block the neighbor's view dropped are invalid too.
		dc.via, dc.deps = via, map[uint32]*chain{d.Via: via}
		if via.deps == nil {
			via.deps = map[uint32]*chain{}
		}
		via.deps[d.Shard] = dc
		s.chains[d.Shard] = dc
		if e := s.replay(ctx, d.Shard); e != nil {
			return nil, e
		}
	}
	// Neighbors replayed before their dependency chains choose again.
	for _, p := range c.Neighbors {
		s.settle(s.chains[p.Shard])
	}
	return s, nil
}

// replay re-verifies archived headers parent first.
func (s *Sync) replay(ctx context.Context, shard uint32) error {
	raws, e := s.store.headers(ctx, shard)
	if e != nil {
		return e
	}
	children := map[core.ID][][]byte{}
	for _, raw := range raws {
		_, p, e := s.v.Link(shard, raw)
		if e != nil {
			return fmt.Errorf("neighbor archive shard %d: %w", shard, e)
		}
		children[p] = append(children[p], raw)
	}
	queue := []core.ID{s.chains[shard].genesis.ID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, raw := range children[id] {
			h, e := s.verify(ctx, shard, raw, false)
			if errors.Is(e, ErrSafetyHalt) {
				continue // archived conflict evidence: the shard stays halted
			}
			if e != nil {
				return fmt.Errorf("neighbor archive shard %d: %w", shard, e)
			}
			queue = append(queue, h.ID)
		}
	}
	return nil
}

// verify checks raw against its known parent and inserts it.
func (s *Sync) verify(ctx context.Context, shard uint32, raw []byte, archive bool) (Header, error) {
	hid, pid, e := s.v.Link(shard, raw)
	if e != nil {
		return Header{}, fmt.Errorf("%w: %v", ErrProvider, e)
	}
	s.mu.Lock()
	c := s.chains[shard]
	parent, ok := c.headers[pid]
	s.mu.Unlock()
	if !ok {
		return Header{}, fmt.Errorf("%w: parent %x of shard %d unknown", ErrUnavailable, pid, shard)
	}
	h, e := s.v.Verify(ctx, shard, raw, parent)
	if e != nil {
		return Header{}, fmt.Errorf("%w: %v", ErrProvider, e)
	}
	if h.Shard != shard || h.ID != hid || h.Parent != pid || h.Height != parent.Height+1 {
		return Header{}, fmt.Errorf("%w: verifier result does not extend its parent", ErrProvider)
	}
	h = h.Clone()
	h.Raw = bytes.Clone(raw)
	s.mu.Lock()
	old := c.head()
	moved, e := c.add(h)
	if moved && !c.descends(c.best, old) {
		s.stats.Reorgs++
	}
	if e == nil && c.via != nil {
		// A new dependency header is new evidence (a referenced block now
		// known, or the dependency's canonical chain changed): the
		// neighbor's choice may follow.
		s.settle(c.via)
	} else if e == nil && len(c.deps) > 0 {
		s.settle(c)
	}
	evidence := c.conflict[1].ID == h.ID
	s.mu.Unlock()
	if e != nil {
		if errors.Is(e, ErrSafetyHalt) {
			// Archive the conflicting header so a restart halts again.
			if archive && evidence {
				return Header{}, errors.Join(e, s.store.putHeader(ctx, h))
			}
			return Header{}, e
		}
		return Header{}, fmt.Errorf("%w: %v", ErrProvider, e)
	}
	if archive {
		if e := s.store.putHeader(ctx, h); e != nil {
			return Header{}, e
		}
	}
	return h, nil
}

func (s *Sync) chain(shard uint32) (*chain, Peer, error) {
	c, ok := s.chains[shard]
	if _, nb := s.peers[shard]; !ok || !nb {
		return nil, Peer{}, fmt.Errorf("shard %d is not a neighbor of %d", shard, s.c.Self)
	}
	return c, s.peers[shard], nil
}

func (s *Sync) header(shard uint32, id core.ID) (Header, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.chains[shard].headers[id]
	return h, ok
}

// sources returns providers, fewest faults first.
func (s *Sync) sources() []Provider {
	s.mu.Lock()
	defer s.mu.Unlock()
	order := slices.Clone(s.srcs)
	slices.SortStableFunc(order, func(a, b source) int {
		switch {
		case a.faults < b.faults:
			return -1
		case a.faults > b.faults:
			return 1
		}
		return 0
	})
	out := make([]Provider, len(order))
	for i, o := range order {
		out[i] = o.p
	}
	return out
}

func (s *Sync) fault(p Provider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats.Faults++
	s.stats.ProviderFaults[p.Name()]++
	for i := range s.srcs {
		if s.srcs[i].p == p {
			s.srcs[i].faults++
		}
	}
}

// try runs fn against each provider until one succeeds. Provider faults
// demote that provider; everything else moves on to the next one.
func (s *Sync) try(ctx context.Context, fn func(context.Context, Provider) error) error {
	var last error = ErrUnavailable
	for _, p := range s.sources() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rctx, cancel := context.WithTimeout(ctx, s.c.Timeout)
		e := fn(rctx, p)
		cancel()
		if e == nil {
			return nil
		}
		if errors.Is(e, ErrSafetyHalt) {
			return e
		}
		if errors.Is(e, ErrProvider) {
			s.fault(p)
		}
		last = e
	}
	s.mu.Lock()
	s.stats.Unavailable++
	s.mu.Unlock()
	if errors.Is(last, ErrUnavailable) {
		return last
	}
	return fmt.Errorf("%w: %v", ErrUnavailable, last)
}

// fetchHeader makes id a verified header, fetching unknown ancestors from p.
func (s *Sync) fetchHeader(ctx context.Context, p Provider, shard uint32, id core.ID) (Header, error) {
	var pending [][]byte
	want := id
	for {
		if h, ok := s.header(shard, want); ok {
			if len(pending) == 0 {
				return h, nil
			}
			break
		}
		if len(pending) == s.c.MaxAncestry {
			return Header{}, fmt.Errorf("%w: shard %d block %x is more than %d headers ahead", ErrUnavailable, shard, id, s.c.MaxAncestry)
		}
		raw, e := p.Block(ctx, shard, want)
		if e != nil {
			return Header{}, e
		}
		got, pid, e := s.v.Link(shard, raw)
		if e != nil {
			return Header{}, fmt.Errorf("%w: %v", ErrProvider, e)
		}
		if got != want {
			return Header{}, fmt.Errorf("%w: served block %x for %x", ErrProvider, got, want)
		}
		pending = append(pending, raw)
		want = pid
	}
	var h Header
	for i := len(pending) - 1; i >= 0; i-- {
		var e error
		if h, e = s.verify(ctx, shard, pending[i], true); e != nil {
			return Header{}, e
		}
	}
	if h.ID != id {
		return Header{}, fmt.Errorf("%w: served block %x for %x", ErrProvider, h.ID, id)
	}
	return h, nil
}

// Header returns the verified header of shard id, fetching it if needed.
func (s *Sync) Header(ctx context.Context, shard uint32, id core.ID) (Header, error) {
	if _, _, e := s.chain(shard); e != nil {
		return Header{}, e
	}
	if h, ok := s.header(shard, id); ok {
		return h, nil
	}
	var out Header
	e := s.try(ctx, func(ctx context.Context, p Provider) error {
		h, e := s.fetchHeader(ctx, p, shard, id)
		out = h
		return e
	})
	return out, e
}

// Discover asks providers for candidates at a local height of shard and
// verifies them by hash. It succeeds when at least one candidate verified.
func (s *Sync) Discover(ctx context.Context, shard uint32, height uint64) error {
	if _, _, e := s.chain(shard); e != nil {
		return e
	}
	return s.try(ctx, func(ctx context.Context, p Provider) error {
		cand, e := p.Height(ctx, shard, height)
		if e != nil {
			return e
		}
		if cand.Height != height {
			return fmt.Errorf("%w: answer for height %d, asked %d", ErrProvider, cand.Height, height)
		}
		first := fmt.Errorf("%w: shard %d has no candidate at height %d", ErrUnavailable, shard, height)
		ok := false
		for _, id := range cand.IDs[:min(len(cand.IDs), s.c.MaxCandidates)] {
			h, e := s.fetchHeader(ctx, p, shard, id)
			if e == nil && h.Height != height {
				e = fmt.Errorf("%w: candidate %x is at height %d, not %d", ErrProvider, id, h.Height, height)
			}
			if errors.Is(e, ErrProvider) || errors.Is(e, ErrSafetyHalt) {
				return e
			}
			if e != nil {
				first = e
				continue
			}
			ok = true
		}
		// The provider's head reveals branches above or beside this height,
		// such as a higher-view rebuild that is shorter than the local head.
		if _, known := s.header(shard, cand.Head); cand.Head != "" && !known {
			if _, e := s.fetchHeader(ctx, p, shard, cand.Head); errors.Is(e, ErrProvider) || errors.Is(e, ErrSafetyHalt) {
				return e
			}
		}
		if e := s.corroborate(ctx, p, shard); errors.Is(e, ErrProvider) {
			return e
		}
		if !ok {
			return first
		}
		return nil
	})
}

// corroborate fetches dependency evidence from p for the branches of shard
// that fork above its finality checkpoint (S5.6): the blocks the first
// header on each side references in a dependency shard, the dependency's
// candidates at that height and p's head of it. Evidence only adds verified
// headers; the choice follows from them. Unavailable evidence is no
// evidence: the current choice stays.
func (s *Sync) corroborate(ctx context.Context, p Provider, shard uint32) error {
	s.mu.Lock()
	c := s.chains[shard]
	if len(c.deps) == 0 || c.halted != nil {
		s.mu.Unlock()
		return nil
	}
	type want struct {
		shard  uint32
		id     core.ID
		height uint64
	}
	var wants []want
	seen := map[core.ID]bool{}
	for id := range c.leaves {
		if len(wants) >= 4*s.c.MaxCandidates {
			break
		}
		if _, ok := c.headers[id]; !ok || !c.descends(id, c.final) {
			continue
		}
		at, forked := c.fork(id)
		if !forked || at <= c.final.Height {
			continue
		}
		side, _ := c.ancestor(id, at)
		firsts := []Header{side}
		if cid, ok := c.canonical(at); ok {
			firsts = append(firsts, c.headers[cid])
		}
		for _, f := range firsts {
			for ds := range c.deps {
				if r, ok := f.Refs[ds]; ok && !seen[r] {
					seen[r] = true
					wants = append(wants, want{shard: ds, id: r})
				}
			}
		}
	}
	s.mu.Unlock()
	for _, w := range wants {
		h, e := s.fetchHeader(ctx, p, w.shard, w.id)
		if errors.Is(e, ErrProvider) {
			return e
		}
		if e != nil {
			continue
		}
		cand, e := p.Height(ctx, w.shard, h.Height)
		if e != nil || cand.Height != h.Height {
			continue
		}
		for _, id := range append(cand.IDs[:min(len(cand.IDs), s.c.MaxCandidates)], cand.Head) {
			if id == "" {
				continue
			}
			if _, known := s.header(w.shard, id); known {
				continue
			}
			if _, e := s.fetchHeader(ctx, p, w.shard, id); errors.Is(e, ErrProvider) {
				return e
			}
		}
	}
	return nil
}

func cmp(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// Head returns the local canonical head of shard.
func (s *Sync) Head(shard uint32) (Header, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, e := s.chain(shard)
	if e != nil {
		return Header{}, e
	}
	return c.head(), c.halted
}

// Reference returns the canonical block of shard at a global slot from the
// local view (cap/shard ReferenceSource). Above the local head it is
// ErrUnavailable; the caller waits or prefetches.
func (s *Sync) Reference(_ context.Context, shard uint32, slot uint64) (core.ID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, p, e := s.chain(shard)
	if e != nil {
		return "", e
	}
	if c.halted != nil {
		return "", c.halted
	}
	if slot < p.Activation {
		return "", fmt.Errorf("shard %d is not active at slot %d", shard, slot)
	}
	id, ok := c.canonical(slot - p.Activation)
	if !ok {
		return "", fmt.Errorf("%w: shard %d slot %d is above the verified head %d", ErrUnavailable, shard, slot, c.head().Height+p.Activation)
	}
	return id, nil
}

// BackReference returns the reference block id of shard holds toward shard
// to (protocol.md 双向校验), read from its verified header.
func (s *Sync) BackReference(ctx context.Context, shard uint32, _ uint64, id core.ID, to uint32) (core.ID, error) {
	h, e := s.Header(ctx, shard, id)
	if e != nil {
		return "", e
	}
	ref, ok := h.Refs[to]
	if !ok {
		return "", fmt.Errorf("shard %d block %x references no block of shard %d", shard, []byte(id), to)
	}
	return ref, nil
}

// VerifyReference checks that id is the canonical block of shard at slot and,
// when prev is set, that its parent is prev (consensus.md 引用连续性, CV-18).
func (s *Sync) VerifyReference(ctx context.Context, shard uint32, slot uint64, id, prev core.ID) error {
	h, e := s.Header(ctx, shard, id)
	if e != nil {
		return e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, p, _ := s.chain(shard)
	if c.halted != nil {
		return c.halted
	}
	if slot < p.Activation || h.Height != slot-p.Activation {
		return fmt.Errorf("shard %d block %x is not at slot %d", shard, id, slot)
	}
	if prev != "" && h.Parent != prev {
		// When prev itself left the canonical chain, the referencing chain
		// is the stale side and rolls back (consensus.md §6.2): wait. A
		// break against a canonical prev is invalid (CV-18).
		if p, ok := c.headers[prev]; ok {
			if got, ok := c.canonical(p.Height); (!ok || got != prev) && c.replaceable(prev) {
				return fmt.Errorf("%w: shard %d previous reference %x left the canonical chain", shardcap.ErrDiverged, shard, prev)
			}
		}
		return fmt.Errorf("shard %d block %x does not extend the previous reference %x", shard, id, prev)
	}
	if got, ok := c.canonical(h.Height); !ok || got != id {
		if c.replaceable(id) {
			// The local view may still move back to it: wait, do not judge.
			return fmt.Errorf("%w: %w: shard %d slot %d", shardcap.ErrDiverged, ErrNotCanonical, shard, slot)
		}
		// Permanently invalid as a reference; a stored block holding it is
		// still an intact record that linked rollback removes.
		return fmt.Errorf("%w: %w: shard %d slot %d conflicts with its finality", ErrNotCanonical, chaincap.ErrDependency, shard, slot)
	}
	return nil
}

// Fork reports whether shard's verified block id has left the local
// canonical chain and the global slot of its lowest non-canonical ancestor
// (cap/shard ReferenceSource). An unknown block is fetched first.
func (s *Sync) Fork(ctx context.Context, shard uint32, id core.ID) (uint64, bool, error) {
	if _, e := s.Header(ctx, shard, id); e != nil {
		return 0, false, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, p, _ := s.chain(shard)
	if c.halted != nil {
		return 0, false, c.halted
	}
	h, forked := c.fork(id)
	return h + p.Activation, forked, nil
}

// Finalized reports whether shard's block id has verified finality evidence.
// A halted shard reports its halt: nothing depending on it may be voted.
func (s *Sync) Finalized(_ context.Context, shard uint32, id core.ID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, e := s.chain(shard)
	if e != nil {
		return false, e
	}
	if c.halted != nil {
		return false, c.halted
	}
	return c.finalized(id), nil
}

// Supported reports whether shard's block id and its canonical descendants
// carry at least need distinct signers (S5x: a parent votes for a head only
// when the child block it references is supported, never waiting for the
// child's finality).
func (s *Sync) Supported(_ context.Context, shard uint32, id core.ID, need int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, e := s.chain(shard)
	if e != nil {
		return false, e
	}
	if c.halted != nil {
		return false, c.halted
	}
	return c.support(id) >= need, nil
}

// Anchor returns the block of shard at its local height on the chain of
// the shard's finality checkpoint, and whether that block is finalized, so
// a child can check its parent's finalized reference (S5x).
func (s *Sync) Anchor(shard uint32, height uint64) (Header, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, e := s.chain(shard)
	if e != nil {
		return Header{}, false, e
	}
	if c.halted != nil {
		return Header{}, false, c.halted
	}
	h, ok := c.ancestor(c.final.ID, height)
	if !ok {
		return Header{}, false, nil
	}
	return h.Clone(), true, nil
}

// Halt is the SafetyHalt evidence of one neighbor (consensus.md §6.2): the
// raw headers whose verified finality records contradict each other.
type Halt struct {
	Shard uint32
	Err   string
	A, B  []byte
}

// Halts returns the evidence of every halted neighbor, by ascending ID.
func (s *Sync) Halts() []Halt {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Halt
	for _, p := range s.c.Neighbors {
		if c := s.chains[p.Shard]; c.halted != nil {
			out = append(out, Halt{Shard: p.Shard, Err: c.halted.Error(), A: bytes.Clone(c.conflict[0].Raw), B: bytes.Clone(c.conflict[1].Raw)})
		}
	}
	return out
}

// List returns the verified complete list shard's block id sends to Self,
// from the cache or archive when its root still matches, otherwise fetched.
func (s *Sync) List(ctx context.Context, shard uint32, id core.ID) ([][]byte, error) {
	h, e := s.Header(ctx, shard, id)
	if e != nil {
		return nil, e
	}
	root, ok := h.Out[s.c.Self]
	if !ok {
		if h.Height == 0 {
			return nil, nil // genesis sends no messages
		}
		return nil, fmt.Errorf("shard %d block %x commits no list to %d", shard, id, s.c.Self)
	}
	k := listKey{shard, id, s.c.Self}
	if items, found, e := s.store.list(ctx, k); e == nil && found {
		if r, e := s.v.OutRoot(h, s.c.Self, items); e == nil && bytes.Equal(r, root) {
			s.count(func(st *Stats) { st.Hits++ })
			return items, nil
		}
		s.store.dropList(k)
	}
	s.count(func(st *Stats) { st.Misses++ })
	var out [][]byte
	e = s.try(ctx, func(ctx context.Context, p Provider) error {
		items, e := s.fetchList(ctx, p, h, root)
		out = items
		return e
	})
	if e != nil {
		return nil, e
	}
	if e := s.store.putList(ctx, k, out); e != nil {
		return nil, e
	}
	return out, nil
}

func (s *Sync) count(fn func(*Stats)) {
	s.mu.Lock()
	fn(&s.stats)
	s.mu.Unlock()
}

// fetchList reassembles all pages of one list from p and checks them against
// root. Pages must agree on block, direction, page count and item count, and
// arrive at their own index: mixing pages of fork blocks, reordering,
// duplicating or dropping pages or items fails.
func (s *Sync) fetchList(ctx context.Context, p Provider, h Header, root []byte) ([][]byte, error) {
	var items [][]byte
	var first Page
	for i := uint32(0); ; i++ {
		pg, e := p.Outbox(ctx, h.Shard, h.ID, s.c.Self, i)
		if e != nil {
			return nil, e
		}
		if i == 0 {
			first = pg
			if pg.Pages == 0 || pg.Pages > s.c.MaxPages || pg.Count > s.c.MaxItems {
				return nil, fmt.Errorf("%w: list of %d pages, %d items exceeds bounds", ErrProvider, pg.Pages, pg.Count)
			}
		}
		if pg.Block != h.ID || pg.NextHop != s.c.Self || pg.Index != i || pg.Pages != first.Pages || pg.Count != first.Count {
			return nil, fmt.Errorf("%w: page %d is not page %d of block %x toward %d", ErrProvider, pg.Index, i, h.ID, s.c.Self)
		}
		if uint64(len(items))+uint64(len(pg.Items)) > uint64(first.Count) {
			return nil, fmt.Errorf("%w: pages hold more than %d items", ErrProvider, first.Count)
		}
		items = append(items, pg.Items...)
		if i+1 == first.Pages {
			break
		}
	}
	if uint32(len(items)) != first.Count {
		return nil, fmt.Errorf("%w: list holds %d of %d items", ErrProvider, len(items), first.Count)
	}
	r, e := s.v.OutRoot(h, s.c.Self, items)
	if e != nil {
		return nil, fmt.Errorf("%w: %v", ErrProvider, e)
	}
	if !bytes.Equal(r, root) {
		return nil, fmt.Errorf("%w: list does not match the out root of block %x", ErrProvider, h.ID)
	}
	return items, nil
}

// refSlot is the global slot the block of Self at slot references on p, false
// while the edge is not yet referencing.
func (s *Sync) refSlot(p Peer, slot uint64) (uint64, bool) {
	start := max(p.Activation, s.c.SelfActivation)
	if slot < start || slot-start < s.c.Delay {
		return 0, false
	}
	return slot - s.c.Delay, true
}

// Inputs returns, by ascending neighbor ID, the referenced blocks and their
// verified lists for a block of Self at global slot, from local data and the
// providers. ErrUnavailable means "wait for dependencies", never "empty".
func (s *Sync) Inputs(ctx context.Context, slot uint64) ([]Input, error) {
	var out []Input
	for _, p := range s.c.Neighbors {
		ref, ok := s.refSlot(p, slot)
		if !ok {
			continue
		}
		id, e := s.Reference(ctx, p.Shard, ref)
		if errors.Is(e, ErrUnavailable) {
			if de := s.Discover(ctx, p.Shard, ref-p.Activation); de != nil {
				return nil, fmt.Errorf("slot %d needs shard %d slot %d: %w", slot, p.Shard, ref, de)
			}
			id, e = s.Reference(ctx, p.Shard, ref)
		}
		if e != nil {
			return nil, fmt.Errorf("slot %d needs shard %d slot %d: %w", slot, p.Shard, ref, e)
		}
		items, e := s.List(ctx, p.Shard, id)
		if e != nil {
			return nil, fmt.Errorf("slot %d needs shard %d block %x: %w", slot, p.Shard, id, e)
		}
		out = append(out, Input{Shard: p.Shard, Slot: ref, Block: id, Items: items})
	}
	return out, nil
}

// Wait retries Inputs with backoff until the slot's dependencies are complete
// or ctx ends. It never substitutes an empty list for missing data.
func (s *Sync) Wait(ctx context.Context, slot uint64) ([]Input, error) {
	start, delay := time.Now(), s.c.Interval
	waited := false
	defer func() {
		if waited {
			s.count(func(st *Stats) { st.Waits++; st.WaitTime += time.Since(start) })
		}
	}()
	for {
		in, e := s.Inputs(ctx, slot)
		if e == nil || !errors.Is(e, ErrUnavailable) {
			return in, e
		}
		waited = true
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w (%v)", e, ctx.Err())
		case <-time.After(delay):
		}
		delay = min(2*delay, 16*s.c.Interval)
	}
}

// Prefetch runs one round: for each neighbor it verifies new heads reported
// by providers and fetches the lists sent to Self for new canonical blocks,
// using the K-slot buffer so execution reads local data.
func (s *Sync) Prefetch(ctx context.Context) error {
	first := s.refreshLocal(ctx)
	for _, p := range s.c.Neighbors {
		if e := s.prefetch(ctx, p.Shard); e != nil && first == nil {
			first = e
		}
	}
	return first
}

func (s *Sync) prefetch(ctx context.Context, shard uint32) error {
	head, e := s.Head(shard)
	if e != nil {
		return e
	}
	for i := 0; i < s.c.Batch; i++ {
		if e := s.Discover(ctx, shard, head.Height+1); e != nil {
			if !errors.Is(e, ErrUnavailable) {
				return e
			}
			break // nothing higher yet; the answer still carried each head
		}
		if head, e = s.Head(shard); e != nil {
			return e
		}
	}
	// Walk back from the head to the newest canonical block with a cached
	// list; after a reorg this reaches the fork point.
	var todo []core.ID
	for h, n := head, 0; n < s.c.Batch; n++ {
		if _, has := h.Out[s.c.Self]; has {
			if _, found, _ := s.store.list(ctx, listKey{shard, h.ID, s.c.Self}); found {
				break
			}
			todo = append(todo, h.ID)
		}
		if h.Height == 0 {
			break
		}
		var ok bool
		if h, ok = s.header(shard, h.Parent); !ok {
			break
		}
	}
	for i := len(todo) - 1; i >= 0; i-- {
		if _, e := s.List(ctx, shard, todo[i]); e != nil {
			return e
		}
	}
	return nil
}

// Run prefetches every Interval until ctx ends. Unavailable data is retried
// on the next round; a safety halt stops the loop.
func (s *Sync) Run(ctx context.Context) error {
	t := time.NewTicker(s.c.Interval)
	defer t.Stop()
	for {
		if e := s.Prefetch(ctx); errors.Is(e, ErrSafetyHalt) {
			return e
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Stats returns a snapshot of the counters.
func (s *Sync) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.stats
	out.ProviderFaults = map[string]uint64{}
	for k, v := range s.stats.ProviderFaults {
		out.ProviderFaults[k] = v
	}
	return out
}
