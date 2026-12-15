package neighbor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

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
}

// ServiceConfig assembles a node's NeighborSync. Endpoints maps each
// neighbor shard (decimal ID) onto the base URLs of its members' APIs.
type ServiceConfig struct {
	Layout    *shardcap.Layout    `json:"layout"`
	Endpoints map[string][]string `json:"endpoints"`
	Interval  string              `json:"interval,omitempty"`
	Timeout   string              `json:"timeout,omitempty"`
	// EvidenceFile, if set, receives one JSON Halt per line when a neighbor
	// shows conflicting finality (consensus.md §6.2 SafetyHalt alert).
	EvidenceFile string `json:"evidenceFile,omitempty"`
	// Dependencies (S5.6 experiment, empty by default) keeps the verified
	// headers of these two-hop shards, fetched from the Via neighbor's
	// endpoints, as dependency evidence for that neighbor's choice. The
	// verifier must list them.
	Dependencies []Dependency `json:"dependencies,omitempty"`
}

// ServiceDeps: the protocol's neighbor verifier and the archive backend.
type ServiceDeps struct {
	Verifier shardcap.NeighborVerifier `json:"verifier"`
	Backend  storagecap.Backend        `json:"backend"`
}

// Service runs a Sync inside a node: it opens the archive on Start,
// prefetches in Run and answers the protocol's ReferenceSource queries.
// Before Start every query is ErrUnavailable.
type Service struct {
	cfg       Config
	v         shardcap.NeighborVerifier
	backend   storagecap.Backend
	providers []Provider
	mu        sync.Mutex
	sync      *Sync
	db        storagecap.Database
	started   chan struct{}
	evidence  string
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
	cfg.Dependencies = c.Dependencies
	s := &Service{cfg: cfg, v: d.Verifier, backend: d.Backend, started: make(chan struct{}), evidence: c.EvidenceFile}
	known := map[uint32]bool{}
	for _, p := range cfg.Neighbors {
		known[p.Shard] = true
	}
	for key, urls := range c.Endpoints {
		id, e := strconv.ParseUint(key, 10, 32)
		if e != nil || !known[uint32(id)] {
			return nil, fmt.Errorf("neighbor service: %q is not a neighbor of shard %d", key, cfg.Self)
		}
		for _, u := range urls {
			cl, e := NewClient(u, &http.Client{Timeout: cfg.Timeout})
			if e != nil {
				return nil, e
			}
			allow := map[uint32]bool{uint32(id): true}
			for _, dep := range c.Dependencies {
				if dep.Via == uint32(id) {
					allow[dep.Shard] = true
				}
			}
			s.providers = append(s.providers, scoped{cl, uint32(id), allow})
		}
	}
	for id := range known {
		if len(c.Endpoints[strconv.FormatUint(uint64(id), 10)]) == 0 {
			return nil, fmt.Errorf("neighbor service: no endpoints for neighbor %d", id)
		}
	}
	return s, nil
}

// scoped restricts a provider to the shard it serves and the dependency
// shards served from that shard's neighbor archive.
type scoped struct {
	Provider
	shard uint32
	allow map[uint32]bool
}

func (p scoped) check(shard uint32) error {
	if !p.allow[shard] {
		return fmt.Errorf("%w: %s serves shard %d", ErrUnavailable, p.Name(), p.shard)
	}
	return nil
}

func (p scoped) Height(ctx context.Context, shard uint32, h uint64) (Candidate, error) {
	if e := p.check(shard); e != nil {
		return Candidate{}, e
	}
	return p.Provider.Height(ctx, shard, h)
}

func (p scoped) Block(ctx context.Context, shard uint32, id core.ID) ([]byte, error) {
	if e := p.check(shard); e != nil {
		return nil, e
	}
	return p.Provider.Block(ctx, shard, id)
}

func (p scoped) Outbox(ctx context.Context, shard uint32, id core.ID, hop, page uint32) (Page, error) {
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

// Stop closes the archive; the service cannot be restarted.
func (s *Service) Stop(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	e := s.db.Close()
	s.db = nil
	return e
}

// Run prefetches until ctx ends (node worker). On a SafetyHalt it writes
// the conflict evidence, stops prefetching and keeps the node up: every
// block of this shard references all neighbors, so production, timeout
// votes and votes stop through the halted references, while the read-only
// interfaces stay available for diagnosis. Recovery is manual (new manifest
// or genesis).
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case <-s.started:
	}
	y := s.Sync()
	e := y.Run(ctx)
	if !errors.Is(e, ErrSafetyHalt) {
		return e
	}
	if e := s.alert(y.Halts()); e != nil {
		return e
	}
	<-ctx.Done()
	return nil
}

// alert appends each halt's evidence to the evidence file.
func (s *Service) alert(halts []Halt) error {
	if s.evidence == "" || len(halts) == 0 {
		return nil
	}
	f, e := os.OpenFile(s.evidence, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if e != nil {
		return fmt.Errorf("neighbor halt evidence: %w", e)
	}
	for _, h := range halts {
		line, _ := json.Marshal(h)
		if _, e = f.Write(append(line, '\n')); e != nil {
			break
		}
	}
	return errors.Join(e, f.Sync(), f.Close())
}

// Sync returns the running Sync, nil before Start.
func (s *Service) Sync() *Sync {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sync
}

func (s *Service) Reference(ctx context.Context, shard uint32, slot uint64) (core.ID, error) {
	y, e := s.open(ctx)
	if e != nil {
		return "", fmt.Errorf("%w: neighbor archive: %v", ErrUnavailable, e)
	}
	return y.Reference(ctx, shard, slot)
}

func (s *Service) VerifyReference(ctx context.Context, shard uint32, slot uint64, id, prev core.ID) error {
	y, e := s.open(ctx)
	if e != nil {
		return fmt.Errorf("%w: neighbor archive: %v", ErrUnavailable, e)
	}
	return y.VerifyReference(ctx, shard, slot, id, prev)
}

func (s *Service) BackReference(ctx context.Context, shard uint32, slot uint64, id core.ID, to uint32) (core.ID, error) {
	y, e := s.open(ctx)
	if e != nil {
		return "", fmt.Errorf("%w: neighbor archive: %v", ErrUnavailable, e)
	}
	return y.BackReference(ctx, shard, slot, id, to)
}

func (s *Service) List(ctx context.Context, shard uint32, id core.ID) ([][]byte, error) {
	y, e := s.open(ctx)
	if e != nil {
		return nil, fmt.Errorf("%w: neighbor archive: %v", ErrUnavailable, e)
	}
	return y.List(ctx, shard, id)
}

func (s *Service) Fork(ctx context.Context, shard uint32, id core.ID) (uint64, bool, error) {
	y, e := s.open(ctx)
	if e != nil {
		return 0, false, fmt.Errorf("%w: neighbor archive: %v", ErrUnavailable, e)
	}
	return y.Fork(ctx, shard, id)
}

func (s *Service) Finalized(ctx context.Context, shard uint32, id core.ID) (bool, error) {
	y, e := s.open(ctx)
	if e != nil {
		return false, fmt.Errorf("%w: neighbor archive: %v", ErrUnavailable, e)
	}
	return y.Finalized(ctx, shard, id)
}

// Anchor delegates to Sync.Anchor (S5x).
func (s *Service) Anchor(shard uint32, height uint64) (shardcap.NeighborHeader, bool, error) {
	y := s.Sync()
	if y == nil {
		return shardcap.NeighborHeader{}, false, ErrUnavailable
	}
	return y.Anchor(shard, height)
}

// Supported delegates to Sync.Supported (S5x).
func (s *Service) Supported(ctx context.Context, shard uint32, id core.ID, need int) (bool, error) {
	y, e := s.open(ctx)
	if e != nil {
		return false, fmt.Errorf("%w: neighbor archive: %v", ErrUnavailable, e)
	}
	return y.Supported(ctx, shard, id, need)
}

var _ shardcap.ReferenceSource = (*Service)(nil)

// ServerConfig names the shard the node serves.
type ServerConfig struct {
	Shard     uint32 `json:"shard"`
	PageItems int    `json:"pageItems,omitempty"`
}

// Ledger is the local read side the server needs.
type Ledger interface {
	core.ChainStore
	core.LedgerBound
}

// ServerDeps: the protocol (a shardcap.NeighborCodec), the ledger, its
// height index and, optionally, the neighbor service whose verified archive
// is served as well.
type ServerDeps struct {
	Protocol  core.Protocol        `json:"protocol"`
	Ledger    Ledger               `json:"ledger"`
	Heights   querycap.HeightIndex `json:"heights"`
	Neighbors *Service             `json:"neighbors,omitempty"`
}

// Server is the D10 read-only API module of a node.
type Server struct {
	cfg   ServerConfig
	d     ServerDeps
	local *Local
}

func NewServer(c ServerConfig, d ServerDeps) (*Server, error) {
	if d.Protocol == nil || d.Ledger == nil || d.Heights == nil {
		return nil, fmt.Errorf("neighbor server: protocol, ledger and heights required")
	}
	codec, ok := d.Protocol.(shardcap.NeighborCodec)
	if !ok {
		return nil, fmt.Errorf("neighbor server: protocol does not serve neighbor data")
	}
	if e := core.RequireCompatible(d.Protocol.Protocol(), d.Ledger, d.Heights); e != nil {
		return nil, e
	}
	local, e := NewLocal(d.Ledger, d.Heights, codec)
	if e != nil {
		return nil, e
	}
	return &Server{cfg: c, d: d, local: local}, nil
}

func (s *Server) Protocol() core.ProtocolDescriptor { return s.d.Protocol.Protocol() }
func (s *Server) LedgerID() *core.LedgerIdentity    { return s.d.Ledger.LedgerID() }

func (s *Server) source(shard uint32) (Serving, bool) {
	if shard == s.cfg.Shard {
		return s.local, true
	}
	if s.d.Neighbors == nil {
		return nil, false
	}
	y := s.d.Neighbors.Sync()
	if y == nil {
		return nil, false
	}
	a, e := y.Serving(shard)
	return a, e == nil
}

func (s *Server) Routes() []httpcap.Route {
	h := Handler(s.source, s.cfg.PageItems)
	return []httpcap.Route{
		{Pattern: "GET /v1/shards/{shard}/heights/{height}", Handler: h},
		{Pattern: "GET /v1/shards/{shard}/blocks/{hash}", Handler: h},
		{Pattern: "GET /v1/shards/{shard}/blocks/{hash}/outbox/{nextHop}", Handler: h},
	}
}

var _ httpcap.RouteProvider = (*Server)(nil)
