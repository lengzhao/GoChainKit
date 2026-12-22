package neighbor

import (
	ordered "cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
)

// Peer is one neighbor of Self and the global slot it was activated at.
type Peer struct {
	Shard      uint64 `json:"shard"`
	Activation uint64 `json:"activation"`
}

// Config bounds what one Sync fetches and trusts.
type Config struct {
	hub            shardcap.NeighborHub
	Self           uint64
	SelfActivation uint64
	Delay          uint64 // K, in global slots
	Neighbors      []Peer
	Timeout        time.Duration // per request; default 3s
	Interval       time.Duration // prefetch period and first retry delay; default 500ms
	MaxPages       uint32        // per list; default 64
	MaxItems       uint32        // per list; default 65536
	MaxAncestry    int           // headers fetched backwards per discovery; default 512
	Batch          int           // heights per prefetch round and peer; default 64
	MaxCandidates  int           // IDs tried per height answer; default 4
	// Trust enables local verification against trusted full nodes; empty
	// for full verification.
	Trust Trust
}

func (c *Config) defaults() error {
	if c.Self == 0 {
		return fmt.Errorf("neighbor sync: shard zero is reserved")
	}
	if c.Delay == 0 {
		return fmt.Errorf("neighbor sync: delay must be positive")
	}
	seen := map[uint64]bool{}
	for _, p := range c.Neighbors {
		if p.Shard == 0 || p.Shard == c.Self || seen[p.Shard] {
			return fmt.Errorf("neighbor sync: invalid neighbor %d", p.Shard)
		}
		seen[p.Shard] = true
	}
	slices.SortFunc(c.Neighbors, func(a, b Peer) int { return ordered.Compare(a.Shard, b.Shard) })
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
	if c.Trust.TTL <= 0 {
		c.Trust.TTL = 2 * time.Second
	}
	return nil
}

// Stats are prefetch and source counters.
type Stats struct {
	Hits, Misses   uint64 // list reads served from cache/archive vs fetched
	Faults         uint64 // responses dropped as provider errors
	Unavailable    uint64 // reads that found no usable provider
	Reorgs         uint64 // canonical head changes that dropped the old head
	Waits          uint64 // Wait calls that had to retry
	WaitTime       time.Duration
	ProviderFaults map[string]uint64
}

// Sync is the node's NeighborSync: it discovers and verifies neighbor
// headers, prefetches the lists sent to Self and answers reference queries
// from local, verified data only.
type Sync struct {
	c     Config
	v     Verifier
	store *Store
	mu    sync.Mutex
	// ns is the neighbor set, replaced whole when a neighbor is adopted
	// at run time (AddNeighbor, serialized by adding).
	ns     atomic.Pointer[neighborSet]
	adding sync.Mutex

	srcs  []source
	stats Stats
	// Derived lists have no independent out root. Rebuild from the executing
	// ledger on restart instead of accepting an unverified archive entry.
	derived    listCache
	trust      Trust
	confirmed  map[trustKey]trusted
	trustStats TrustStats
}

// neighborSet is an immutable neighbor list with each neighbor's chain;
// the chains themselves are guarded by Sync.mu.
type neighborSet struct {
	list   []Peer // ascending by shard
	chains map[uint64]*chain
	peers  map[uint64]Peer
}

func (s *Sync) set() *neighborSet { return s.ns.Load() }

// New builds a Sync and replays the archived headers of every neighbor
// through the Verifier, so data fetched before an outage stays usable.
func New(ctx context.Context, c Config, v Verifier, store *Store, providers ...Provider) (*Sync, error) {
	if v == nil || store == nil {
		return nil, fmt.Errorf("neighbor sync: verifier and store required")
	}
	if e := c.defaults(); e != nil {
		return nil, e
	}
	s := &Sync{c: c, v: v, store: store, trust: c.Trust, confirmed: map[trustKey]trusted{}}
	s.ns.Store(&neighborSet{chains: map[uint64]*chain{}, peers: map[uint64]Peer{}})
	s.stats.ProviderFaults = map[string]uint64{}
	for _, p := range providers {
		s.srcs = append(s.srcs, source{p: p})
	}
	for _, p := range c.Neighbors {
		if e := s.AddNeighbor(ctx, p); e != nil {
			return nil, e
		}
	}
	return s, nil
}

// AddNeighbor starts following p, a neighbor adopted at run time
// (root-management.md §3), with extra providers for it. The verifier must
// already know p's identity. Adding a known neighbor again is a no-op.
func (s *Sync) AddNeighbor(ctx context.Context, p Peer, providers ...Provider) error {
	s.adding.Lock()
	defer s.adding.Unlock()
	trial := s.trial(s.v)
	if err := trial.add(ctx, p, providers...); err != nil {
		return err
	}
	s.publish(trial)
	return nil
}

// A trial shares only already published chains. Replay touches new chains
// exclusively, so no live chain or provider changes before publication.
func (s *Sync) trial(v Verifier) *Sync {
	trial := &Sync{v: v, store: s.store, c: s.c}
	trial.ns.Store(s.set())
	return trial
}

func (s *Sync) publish(trial *Sync) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.srcs = append(s.srcs, trial.srcs...)
	s.ns.Store(trial.set())
}

func (s *Sync) add(ctx context.Context, p Peer, providers ...Provider) error {
	old := s.set()
	if q, ok := old.peers[p.Shard]; ok {
		if q != p {
			return fmt.Errorf("neighbor sync: shard %d already follows activation %d", p.Shard, q.Activation)
		}
		return nil
	}
	if p.Shard == 0 || p.Shard == s.c.Self {
		return fmt.Errorf("neighbor sync: invalid neighbor %d", p.Shard)
	}
	g, e := s.v.Genesis(p.Shard)
	if e != nil {
		return e
	}
	if g.Shard != p.Shard || g.Height != 0 || g.ID == "" {
		return fmt.Errorf("neighbor sync: invalid genesis of shard %d", p.Shard)
	}
	next := &neighborSet{list: append(slices.Clone(old.list), p), chains: maps.Clone(old.chains), peers: maps.Clone(old.peers)}
	slices.SortFunc(next.list, func(a, b Peer) int { return ordered.Compare(a.Shard, b.Shard) })
	next.chains[p.Shard], next.peers[p.Shard] = newChain(g.Clone()), p
	for _, pr := range providers {
		s.srcs = append(s.srcs, source{p: pr})
	}
	s.ns.Store(next)
	return s.replay(ctx, p.Shard)
}

// Neighbors returns the followed neighbors, ascending by shard.
func (s *Sync) Neighbors() []Peer { return slices.Clone(s.set().list) }

func (s *Sync) count(fn func(*Stats)) {
	s.mu.Lock()
	fn(&s.stats)
	s.mu.Unlock()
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
