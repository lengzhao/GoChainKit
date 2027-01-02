package neighbor

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	querycap "github.com/lengzhao/GoChainKit/cap/query"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	storagecap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("replication/neighbor", NewService)
	pluginkit.Register("replication/neighbor/server", NewServer)
	pluginkit.Register("replication/neighbor/hub", func(c HubConfig, _ struct{}) (*Hub, error) { return &Hub{requireJoined: c.RequireJoined}, nil })
}

// ServiceConfig assembles a node's NeighborSync. Endpoints maps each
// neighbor shard (decimal ID) onto the base URLs of its members' APIs.
type ServiceConfig struct {
	Layout    *shardcap.Layout    `json:"layout"`
	Endpoints map[string][]string `json:"endpoints"`
	// Trusted switches to local verification (docs/sharding/verification-modes.md): it maps each neighbor shard onto the API base URLs of trusted
	// full nodes serving it; every reference must match all of them.
	Trusted map[string][]string `json:"trusted,omitempty"`
	// TrustQuorum is how many trusted nodes of a shard must agree (default
	// 1); a contradicting one always leaves the reference unknown.
	TrustQuorum int    `json:"trustQuorum,omitempty"`
	TrustTTL    string `json:"trustTTL,omitempty"`
	Interval    string `json:"interval,omitempty"`
	Timeout     string `json:"timeout,omitempty"`
}

// ServiceDeps: the protocol's neighbor verifier, the archive backend and,
// on a full-verification node, the hub of the shards it executes itself:
// their fully validated ledgers replace remote endpoints.
type ServiceDeps struct {
	Verifier shardcap.NeighborVerifier `json:"verifier"`
	Backend  storagecap.Backend        `json:"backend"`
	Hub      shardcap.NeighborHub      `json:"hub,omitempty"`
	// Topology adds neighbors registered at run time; they are read from
	// the hub, so it needs full verification.
	Topology shardcap.Topology `json:"topology,omitempty"`
}

// Service runs a Sync inside a node: it opens the archive on Start,
// prefetches in Run and answers the protocol's ReferenceSource queries.
// Before Start every query is ErrUnavailable.
type Service struct {
	unsubscribe func()
	hub         shardcap.NeighborHub
	cfg         Config
	v           shardcap.NeighborVerifier
	backend     storagecap.Backend
	providers   []Provider
	mu          sync.Mutex
	sync        *Sync
	db          storagecap.Database
	started     chan struct{}
}

func duration(s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	d, e := time.ParseDuration(s)
	if e != nil || d <= 0 {
		return 0, fmt.Errorf("neighbor: invalid duration %q", s)
	}
	return d, nil
}

// NewService validates the configuration; it does no I/O.
func NewService(c ServiceConfig, d ServiceDeps) (*Service, error) {
	if c.Layout == nil || d.Verifier == nil || d.Backend == nil {
		return nil, fmt.Errorf("neighbor service: layout, verifier and backend required")
	}
	cfg, e := ConfigFor(c.Layout)
	if e != nil {
		return nil, e
	}
	if cfg.Interval, e = duration(c.Interval, 200*time.Millisecond); e != nil {
		return nil, e
	}
	if cfg.Timeout, e = duration(c.Timeout, 3*time.Second); e != nil {
		return nil, e
	}
	s := &Service{hub: d.Hub, cfg: cfg, v: d.Verifier, backend: d.Backend, started: make(chan struct{})}
	known := map[uint64]bool{}
	for _, p := range cfg.Neighbors {
		known[p.Shard] = true
	}
	covered := map[uint64]bool{}
	if d.Hub != nil {
		for id := range known {
			s.providers = append(s.providers, scoped{hubProvider{d.Hub, id}, id})
			covered[id] = true
		}
	}
	remote := func(m map[string][]string) ([]Provider, error) {
		var out []Provider
		for key, urls := range m {
			id, e := strconv.ParseUint(key, 10, 64)
			if e != nil || !known[id] {
				return nil, fmt.Errorf("neighbor service: %q is not a neighbor of shard %d", key, cfg.Self)
			}
			for _, u := range urls {
				cl, e := NewClient(u, &http.Client{Timeout: cfg.Timeout})
				if e != nil {
					return nil, e
				}
				out = append(out, scoped{cl, id})
			}
		}
		return out, nil
	}
	ps, e := remote(c.Endpoints)
	if e != nil {
		return nil, e
	}
	s.providers = append(s.providers, ps...)
	if cfg.Trust.Nodes, e = remote(c.Trusted); e != nil {
		return nil, e
	}
	if cfg.Trust.TTL, e = duration(c.TrustTTL, 2*time.Second); e != nil {
		return nil, e
	}
	if c.TrustQuorum < 0 {
		return nil, fmt.Errorf("neighbor service: negative trust quorum")
	}
	cfg.Trust.Quorum = c.TrustQuorum
	if len(c.Trusted) > 0 && d.Hub != nil {
		return nil, fmt.Errorf("neighbor service: trusted nodes are for local verification, local ledgers for full verification")
	}
	for id := range known {
		key := strconv.FormatUint(id, 10)
		if !covered[id] && len(c.Endpoints[key]) == 0 {
			return nil, fmt.Errorf("neighbor service: no endpoints for neighbor %d", id)
		}
		if len(c.Trusted) > 0 && len(c.Trusted[key]) == 0 {
			return nil, fmt.Errorf("neighbor service: no trusted full node for neighbor %d", id)
		}
	}
	cfg.hub = d.Hub
	s.cfg = cfg
	if d.Topology != nil {
		if d.Hub == nil {
			return nil, fmt.Errorf("neighbor service: a dynamic topology needs full verification (hub)")
		}
		if _, ok := s.v.(candidateVerifier); !ok {
			return nil, fmt.Errorf("neighbor service: dynamic verifier must support candidate verification")
		}
		stop, err := d.Topology.Subscribe(s.adopt)
		if err != nil {
			return nil, err
		}
		s.unsubscribe = sync.OnceFunc(stop)
	}
	return s, nil
}

type candidateVerifier interface {
	CandidateVerifier(*shardcap.NeighborUpdate) (shardcap.NeighborVerifier, error)
}

// An unopened service must not start from a half-updated configuration.
// A running service remains readable while the private archive replays.
func (s *Service) adopt(ctx context.Context, u *shardcap.NeighborUpdate) (func(bool), error) {
	self := s.cfg.Self
	var peers []Peer
	for _, sp := range u.Added {
		if sp.ID != self && (sp.ID == self>>1 || sp.ID>>1 == self) {
			peers = append(peers, Peer{Shard: sp.ID, Activation: sp.Activation})
		}
	}
	if len(peers) == 0 {
		return nil, nil
	}
	sourceFor := func(p Peer) Provider { return scoped{hubProvider{s.hub, p.Shard}, p.Shard} }
	s.mu.Lock()
	y := s.sync
	if y == nil {
		return func(commit bool) {
			defer s.mu.Unlock()
			if !commit {
				return
			}
			for _, p := range peers {
				if !slices.ContainsFunc(s.cfg.Neighbors, func(q Peer) bool { return q.Shard == p.Shard }) {
					s.cfg.Neighbors = append(s.cfg.Neighbors, p)
					s.providers = append(s.providers, sourceFor(p))
				}
			}
		}, nil
	}
	s.mu.Unlock()
	verifier, err := s.v.(candidateVerifier).CandidateVerifier(u)
	if err != nil {
		return nil, err
	}
	if capability.IsNil(verifier) {
		return nil, fmt.Errorf("neighbor service: missing candidate verifier")
	}
	y.adding.Lock()
	trial := y.trial(verifier)
	for _, p := range peers {
		if err := trial.add(ctx, p, sourceFor(p)); err != nil {
			y.adding.Unlock()
			return nil, fmt.Errorf("prepare neighbor %d: %w", p.Shard, err)
		}
	}
	return func(commit bool) {
		defer y.adding.Unlock()
		if commit {
			y.publish(trial)
		}
	}, nil
}

// Hub collects the ledgers of every shard a full-verification process
// executes. Each shard's server registers its own chain; neighbor services
// read them in-process. Plugins cannot depend on each other's protocols
// directly (a protocol needs its references at construction), so lookups
// happen per request.
type Hub struct {
	requireJoined bool
	branchGroup
	mu     sync.RWMutex
	shards map[uint64]shardcap.LocalChain
}

type HubConfig struct {
	RequireJoined bool `json:"requireJoined,omitempty"`
}

func NewHub(struct{}, struct{}) (*Hub, error) { return &Hub{}, nil }

func (h *Hub) Register(id uint64, chain shardcap.LocalChain) (func(), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if chain == nil {
		return nil, fmt.Errorf("neighbor hub: missing chain")
	}
	if h.shards == nil {
		h.shards = make(map[uint64]shardcap.LocalChain)
	}
	if _, dup := h.shards[id]; dup {
		return nil, fmt.Errorf("neighbor hub: shard %d registered twice", id)
	}
	h.shards[id] = chain
	return sync.OnceFunc(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.shards, id)
	}), nil
}

func (h *Hub) Lookup(shard uint64) (shardcap.LocalChain, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	l, ok := h.shards[shard]
	if !ok {
		return nil, fmt.Errorf("%w: shard %d is not executed in this process", ErrUnavailable, shard)
	}
	// Registration precedes Start for nested nodes. During that window a
	// prefetch must wait instead of reading a yet unopened database.
	if h.requireJoined && h.ledgers[shard] == nil {
		return nil, fmt.Errorf("%w: shard %d not joined", ErrUnavailable, shard)
	}
	// Only the joined ledger can attest to installed decisions. The
	// registered server may expose just the public codec and read APIs.
	if peer, ok := h.ledgers[shard].(decisionLedger); ok {
		return decidedChain{LocalChain: l, shard: shard, peer: peer}, nil
	}
	return l, nil
}

// hubProvider reads a shard this process executes itself.
type hubProvider struct {
	hub   shardcap.NeighborHub
	shard uint64
}

func (p hubProvider) Name() string { return fmt.Sprintf("local/%d", p.shard) }

func (p hubProvider) Height(ctx context.Context, _ uint64, h uint64) (Candidate, error) {
	l, e := p.hub.Lookup(p.shard)
	if e != nil {
		return Candidate{}, localLookupError(e)
	}
	v, err := l.LocalCandidate(ctx, h)
	return Candidate(v), localLookupError(err)
}

func (p hubProvider) Block(ctx context.Context, _ uint64, id core.ID) ([]byte, error) {
	l, e := p.hub.Lookup(p.shard)
	if e != nil {
		return nil, localLookupError(e)
	}
	raw, err := l.Block(ctx, id)
	return raw, localLookupError(err)
}

func (p hubProvider) Outbox(ctx context.Context, _ uint64, id core.ID, hop uint64, page uint32) (Page, error) {
	l, e := p.hub.Lookup(p.shard)
	if e != nil {
		return Page{}, e
	}
	items, e := l.Outbox(ctx, id, hop)
	if e != nil {
		return Page{}, e
	}
	if page != 0 {
		return Page{}, fmt.Errorf("%w: local list is one page", ErrUnavailable)
	}
	return Page{Block: id, NextHop: hop, Pages: 1, Count: uint32(len(items)), Items: items}, nil
}

// scoped restricts a provider to the shard it serves.
type scoped struct {
	Provider
	shard uint64
}

func (p scoped) check(shard uint64) error {
	if shard != p.shard {
		return fmt.Errorf("%w: %s serves shard %d", ErrUnavailable, p.Name(), p.shard)
	}
	return nil
}

func (p scoped) Height(ctx context.Context, shard uint64, h uint64) (Candidate, error) {
	if e := p.check(shard); e != nil {
		return Candidate{}, e
	}
	return p.Provider.Height(ctx, shard, h)
}

func (p scoped) Block(ctx context.Context, shard uint64, id core.ID) ([]byte, error) {
	if e := p.check(shard); e != nil {
		return nil, e
	}
	return p.Provider.Block(ctx, shard, id)
}

func (p scoped) Outbox(ctx context.Context, shard uint64, id core.ID, hop uint64, page uint32) (Page, error) {
	if e := p.check(shard); e != nil {
		return Page{}, e
	}
	return p.Provider.Outbox(ctx, shard, id, hop, page)
}

// Start opens the archive and replays it. The protocol may need references
// before the node starts its resources (ledger recovery validates the head),
// so the first query starts the service too; later calls are no-ops.
func (s *Service) Start(ctx context.Context) error {
	_, e := s.open(ctx)
	if e != nil && s.unsubscribe != nil {
		s.unsubscribe()
	}
	return e
}

func (s *Service) open(ctx context.Context) (*Sync, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sync != nil {
		return s.sync, nil
	}
	db, e := s.backend.Open(ctx)
	if e != nil {
		return nil, e
	}
	store, e := NewStore(ctx, db)
	var y *Sync
	if e == nil {
		y, e = New(ctx, s.cfg, s.v, store, s.providers...)
	}
	if e != nil {
		return nil, errors.Join(e, db.Close())
	}
	s.sync, s.db = y, db
	close(s.started)
	return y, nil
}

func (s *Service) Close(ctx context.Context) error { return s.Stop(ctx) }

// Stop closes the archive; the service cannot be restarted.
func (s *Service) Stop(context.Context) error {
	if s.unsubscribe != nil {
		s.unsubscribe()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	e := s.db.Close()
	s.db = nil
	return e
}

// Run prefetches until ctx ends (node worker).
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case <-s.started:
	}
	return s.Sync().Run(ctx)
}

// Sync returns the running Sync, nil before Start.
func (s *Service) Sync() *Sync {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sync
}

func (s *Service) archiveError(err error) error {
	if s.hub != nil {
		return fmt.Errorf("neighbor archive: %w", localFailure(err))
	}
	return fmt.Errorf("%w: neighbor archive: %v", ErrUnavailable, err)
}

func (s *Service) Reference(ctx context.Context, shard uint64, slot uint64) (core.ID, error) {
	y, e := s.open(ctx)
	if e != nil {
		return "", s.archiveError(e)
	}
	id, e := y.Reference(ctx, shard, slot)
	if e != nil || s.hub == nil {
		return id, e
	}
	// Full nodes prefetch asynchronously. A tip change may already be
	// committed locally while the archive still names a displaced placeholder.
	l, e := s.hub.Lookup(shard)
	if e != nil {
		return "", localLookupError(e)
	}
	h, ok := y.header(shard, id)
	if !ok {
		return "", ErrUnavailable
	}
	if e = l.CheckDraft(ctx, h, s.cfg.Delay); e != nil {
		return "", localLookupError(e)
	}
	return id, nil
}

func (s *Service) VerifyReference(ctx context.Context, shard uint64, slot uint64, id, prev core.ID) error {
	y, e := s.open(ctx)
	if e != nil {
		return s.archiveError(e)
	}
	return y.VerifyReference(ctx, shard, slot, id, prev)
}

func (s *Service) BackReference(ctx context.Context, shard uint64, slot uint64, id core.ID, to uint64) (core.ID, error) {
	y, e := s.open(ctx)
	if e != nil {
		return "", s.archiveError(e)
	}
	return y.BackReference(ctx, shard, slot, id, to)
}

func (s *Service) List(ctx context.Context, shard uint64, id core.ID) ([][]byte, error) {
	y, e := s.open(ctx)
	if e != nil {
		return nil, s.archiveError(e)
	}
	return y.List(ctx, shard, id)
}

// Header returns the verified header of shard's block id.
func (s *Service) Header(ctx context.Context, shard uint64, id core.ID) (Header, error) {
	y, e := s.open(ctx)
	if e != nil {
		return Header{}, s.archiveError(e)
	}
	return y.Header(ctx, shard, id)
}

var _ shardcap.ReferenceSource = (*Service)(nil)

// ServerConfig names the shard the node serves.
type ServerConfig struct {
	Shard     uint64 `json:"shard"`
	PageItems int    `json:"pageItems,omitempty"`
}

// Ledger identifies the local chain. NewServer also checks for the block
// receipt reader needed to serve outputs after a cache miss.
type Ledger interface {
	core.ChainStore
	core.LedgerBound
}

// Archive is the read-only neighbor view needed by the HTTP server.
type Archive interface {
	Serving(uint64) (Serving, error)
	Stats() Stats
	TrustStats() TrustStats
	Neighbors() []Peer
	Head(uint64) (Header, error)
}

type ArchiveProvider interface {
	Archive() Archive
	UsesTrust() bool
}

func (s *Service) Archive() Archive {
	if y := s.Sync(); y != nil {
		return y
	}
	return nil
}

func (s *Service) UsesTrust() bool { return len(s.cfg.Trust.Nodes) != 0 }

type ServingProtocol interface {
	core.ProtocolBound
	shardcap.NeighborCodec
}

// ServerDeps binds the codec to its ledger and height index. Ledger wrappers
// must forward query.BlockReceipts from the same ledger. The neighbor service
// optionally supplies a verified archive.
type ServerDeps struct {
	Protocol  ServingProtocol      `json:"protocol"`
	Ledger    Ledger               `json:"ledger"`
	Heights   querycap.HeightIndex `json:"heights"`
	Neighbors ArchiveProvider      `json:"neighbors,omitempty"`
	// Hub, on a full-verification node, receives this shard's chain for the
	// neighbor services of the other shards in the process.
	Hub shardcap.NeighborHub `json:"hub,omitempty"`
}

// Server is the D10 read-only API module of a node.
type Server struct {
	cfg     ServerConfig
	d       ServerDeps
	local   *Local
	release func()
}

func NewServer(c ServerConfig, d ServerDeps) (*Server, error) {
	if capability.IsNil(d.Protocol) || capability.IsNil(d.Ledger) || capability.IsNil(d.Heights) {
		return nil, fmt.Errorf("neighbor server: protocol, ledger and heights required")
	}
	if e := core.RequireCompatible(d.Protocol.Protocol(), d.Ledger, d.Heights); e != nil {
		return nil, e
	}
	if owner, ok := d.Heights.(core.LedgerBound); ok && (owner.LedgerID() == nil || owner.LedgerID() != d.Ledger.LedgerID()) {
		return nil, core.ErrLedgerMismatch
	}
	if _, ok := d.Ledger.(querycap.BlockReceipts); !ok {
		return nil, fmt.Errorf("neighbor server: ledger must implement query.BlockReceipts (ReceiptBlock) to serve uncached outputs")
	}
	local, e := NewLocal(d.Ledger, d.Heights, d.Protocol)
	if e != nil {
		return nil, e
	}
	srv := &Server{cfg: c, d: d, local: local}
	if d.Hub != nil {
		srv.release, e = d.Hub.Register(c.Shard, local)
		if e != nil {
			return nil, e
		}
	}
	return srv, nil
}

// Close withdraws this shard's chain from the hub, so a shard assembled at
// run time can be assembled again after a failed start.
func (s *Server) Close(context.Context) error {
	if s.release != nil {
		s.release()
	}
	return nil
}

func (s *Server) Protocol() core.ProtocolDescriptor { return s.d.Protocol.Protocol() }
func (s *Server) LedgerID() *core.LedgerIdentity    { return s.d.Ledger.LedgerID() }

func (s *Server) source(shard uint64) (Serving, bool) {
	if shard == s.cfg.Shard {
		return s.local, true
	}
	if s.d.Neighbors == nil {
		return nil, false
	}
	y := s.d.Neighbors.Archive()
	if y == nil {
		return nil, false
	}
	a, e := y.Serving(shard)
	return a, e == nil
}

func (s *Server) Routes() []httpcap.Route {
	return append(s.RecoveryRoutes(), httpcap.Route{Pattern: "GET /v1/chain/finality/{height}", Handler: http.HandlerFunc(s.finality)}, httpcap.Route{Pattern: "GET /v1/neighbor/status", Handler: http.HandlerFunc(s.status)})
}

func (s *Server) RecoveryRoutes() []httpcap.Route {
	h := Handler(s.source, s.cfg.PageItems)
	return []httpcap.Route{
		{Pattern: "GET /v1/shards/{shard}/heights/{height}", Handler: h},
		{Pattern: "GET /v1/shards/{shard}/blocks/{hash}", Handler: h},
		{Pattern: "GET /v1/shards/{shard}/blocks/{hash}/outbox/{nextHop}", Handler: h},
	}
}

// Status is GET /v1/neighbor/status: how this node confirms its neighbors.
type Status struct {
	Shard uint64 `json:"shard"`
	// Mode is "full" (neighbors executed or verified from local history) or
	// "local" (checked against trusted full nodes).
	Mode  string      `json:"mode"`
	Heads []Head      `json:"heads"`
	Sync  *Stats      `json:"sync,omitempty"`
	Trust *TrustStats `json:"trust,omitempty"`
}

// Head is one neighbor's verified canonical head.
type Head struct {
	Shard     uint64 `json:"shard"`
	Height    uint64 `json:"height"`
	ID        string `json:"id"`
	Finalized uint64 `json:"finalized"`
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	out := Status{Shard: s.cfg.Shard, Mode: "full", Heads: []Head{}}
	if s.d.Neighbors != nil {
		if s.d.Neighbors.UsesTrust() {
			out.Mode = "local"
		}
		if y := s.d.Neighbors.Archive(); y != nil {
			st, tr := y.Stats(), y.TrustStats()
			out.Sync, out.Trust = &st, &tr
			for _, p := range y.Neighbors() {
				if h, e := y.Head(p.Shard); e == nil {
					out.Heads = append(out.Heads, Head{Shard: p.Shard, Height: h.Height, ID: hex.EncodeToString([]byte(h.ID)), Finalized: h.Finalized})
				}
			}
		}
	}
	reply(w, r, out, nil)
}

var _ httpcap.RouteProvider = (*Server)(nil)
