package shard

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"

	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
)

func init() {
	pluginkit.Register("shard/expander", NewExpander)
	pluginkit.Register("shard/attached-hub", attachedHub)
	pluginkit.Register("shard/attached-topology", attachedTopology)
}

// ExpanderConfig: the node directory, the API address of every shard the
// configured graph runs (decimal ID → host:port) and the expansion ports.
type ExpanderConfig struct {
	Member    string            `json:"member,omitempty"`
	Directory string            `json:"directory"`
	Endpoints map[string]string `json:"endpoints"`
	Expand    Expand            `json:"expand"`
	// Interval between root finality checks; default 500ms.
	Interval string `json:"interval,omitempty"`
}

// RootProtocol supplies confirmation progress for the expander's ledger.
type RootProtocol interface {
	core.ProtocolBound
	shardcap.ConfirmationProvider
}

// ExpansionTopology supplies the adopted view and builds the graph for a
// newly activated shard using the same plan that produced its genesis.
type ExpansionTopology interface {
	shardcap.Topology
	Advance(context.Context, []shardcap.Registration, uint64) ([]uint64, error)
	Horizon() uint64
	Manifest() *Manifest
	Ordinal(uint64) (int, bool)
	Registrations() []shardcap.Registration
	Table(uint64) (map[uint64]shardcap.Chain, error)
	NestedGraph(uint64, string, Endpoint, string, string) (map[string]any, error)
}

func (t *Topology) NestedGraph(id uint64, dir string, ep Endpoint, key, member string) (map[string]any, error) {
	return t.platformPlan().nestedGraph(id, dir, ep, key, member)
}

// ExpanderDeps: the topology it grows, the root chain it reads finality and
// registrations from, and the process hub new shards join.
type ExpanderDeps struct {
	Registry shardcap.RegistryReader `json:"registry"`
	Topology ExpansionTopology       `json:"topology"`
	Root     core.LedgerReader       `json:"root"`
	Protocol RootProtocol            `json:"protocol"`
	Hub      shardcap.NeighborHub    `json:"hub"`
}

// Expander adopts the root management contract's registrations once their
// root block is final and runs the shards they create in this process,
// beside the running ones (root-management.md §3). It never stops or
// rebuilds a running shard. A failed adoption leaves the horizon where it
// was, so no shard builds or accepts a block past it; a shard that fails to
// start is retried and its neighbors wait for its data.
type Expander struct {
	confirmed shardcap.ConfirmationReader
	cfg       ExpanderConfig
	d         ExpanderDeps
	key       string
	interval  time.Duration
	static    map[uint64]bool

	mu      sync.Mutex
	final   uint64 // last root finalized slot adopted
	adopted bool
	lastErr string
	running map[uint64]*nested
}

type nested struct {
	api     string
	err     error
	retry   time.Time
	stopped chan struct{}
}

// attachments lend process-wide objects to the graphs of adopted shards.
var attachments sync.Map // key → *Expander

func NewExpander(c ExpanderConfig, d ExpanderDeps) (*Expander, error) {
	if capability.IsNil(d.Topology) || capability.IsNil(d.Root) || capability.IsNil(d.Protocol) || capability.IsNil(d.Hub) {
		return nil, fmt.Errorf("shard expander: topology, root ledger, root protocol and hub required")
	}
	if e := core.RequireCompatible(d.Protocol.Protocol(), d.Root); e != nil {
		return nil, e
	}
	iv := 500 * time.Millisecond
	if c.Interval != "" {
		var e error
		if iv, e = time.ParseDuration(c.Interval); e != nil || iv <= 0 {
			return nil, fmt.Errorf("shard expander: invalid interval %q", c.Interval)
		}
	}
	if d.Registry == nil {
		return nil, fmt.Errorf("shard expander: registry reader required")
	}
	confirmed, err := d.Protocol.NewConfirmationReader(d.Root)
	if err != nil {
		return nil, fmt.Errorf("shard expander: %w", err)
	}
	if confirmed == nil {
		return nil, fmt.Errorf("shard expander: missing confirmation reader")
	}
	x := &Expander{confirmed: confirmed, cfg: c, d: d, interval: iv, static: map[uint64]bool{}, running: map[uint64]*nested{}}
	for k := range c.Endpoints {
		id, e := strconv.ParseUint(k, 10, 64)
		if e != nil {
			return nil, fmt.Errorf("shard expander: endpoint key %q", k)
		}
		x.static[id] = true
	}
	x.key = fmt.Sprintf("%p", x)
	attachments.Store(x.key, x)
	return x, nil
}

func (x *Expander) Protocol() core.ProtocolDescriptor { return x.d.Protocol.Protocol() }
func (x *Expander) LedgerID() *core.LedgerIdentity    { return x.d.Root.LedgerID() }

// Close releases the attachment key.
func (x *Expander) Close(context.Context) error {
	attachments.Delete(x.key)
	return nil
}

// Run checks root finality every interval until ctx ends, then waits for
// the shards it started.
func (x *Expander) Run(ctx context.Context) error {
	t := time.NewTicker(x.interval)
	defer t.Stop()
	for {
		x.step(ctx)
		select {
		case <-ctx.Done():
			x.mu.Lock()
			var wait []chan struct{}
			for _, n := range x.running {
				if n.stopped != nil {
					wait = append(wait, n.stopped)
				}
			}
			x.mu.Unlock()
			for _, w := range wait {
				<-w
			}
			return nil
		case <-t.C:
		}
	}
}

// rootFinal returns the root's finalized checkpoint on the local head.
func (x *Expander) rootFinal(ctx context.Context) (uint64, core.ID, error) {
	head, e := x.d.Root.Head(ctx)
	if e != nil {
		return 0, "", e
	}
	return x.confirmed(ctx, head)
}

// Observe adopts the registry of the root block finalized at slot final
// (id) into the topology. Repeated or older notifications are no-ops.
func (x *Expander) Observe(ctx context.Context, final uint64, id core.ID) ([]uint64, error) {
	x.mu.Lock()
	last := x.final
	done := x.adopted && final <= last
	x.mu.Unlock()
	if done {
		// Parent execution can catch up without a new root confirmation.
		regs := x.d.Topology.Registrations()
		if !slices.ContainsFunc(regs, func(r shardcap.Registration) bool { return len(r.ParentBlock) == 0 }) {
			return nil, nil
		}
		return x.resolve(ctx, regs, last)
	}
	snap, e := x.d.Root.Snapshot(ctx, id)
	if e != nil {
		return nil, e
	}
	regs, e := x.d.Registry(ctx, snap)
	if ce := snap.Close(); e == nil {
		e = ce
	}
	if e != nil {
		return nil, e
	}
	added, e := x.resolve(ctx, regs, final)
	if e != nil {
		return nil, e
	}
	x.mu.Lock()
	x.final, x.adopted = final, true
	x.mu.Unlock()
	return added, nil
}

// resolve uses only the fully executed local canonical chain. Slot H-K
// is global, whereas LocalCandidate takes a height relative to the parent.
func (x *Expander) resolve(ctx context.Context, regs []shardcap.Registration, final uint64) ([]uint64, error) {
	mf := x.d.Topology.Manifest()
	k := mf.Delay()
	for i, r := range regs {
		if known, err := mf.Shard(r.ID); err == nil {
			regs[i].ParentBlock = slices.Clone([]byte(known.ParentBlock))
			continue
		}
		regs[i].ParentBlock = nil
		parent, err := mf.Shard(r.ID >> 1)
		if err != nil {
			continue
		}
		if r.Activation < k || r.Activation-k < parent.Activation {
			return nil, fmt.Errorf("invalid parent slot of shard %d", r.ID)
		}
		height := r.Activation - k - parent.Activation
		chain, err := x.d.Hub.Lookup(parent.ID)
		if errors.Is(err, shardcap.ErrUnavailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		c, err := chain.LocalCandidate(ctx, height)
		if errors.Is(err, shardcap.ErrUnavailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(c.IDs) == 0 || c.HeadHeight < height {
			continue
		}
		if c.Height != height || len(c.IDs[0]) != shardcap.HashSize {
			return nil, fmt.Errorf("invalid canonical parent at %d/%d", parent.ID, height)
		}
		regs[i].ParentBlock = []byte(c.IDs[0])
	}
	return x.d.Topology.Advance(ctx, regs, final)
}

func (x *Expander) step(ctx context.Context) {
	final, id, e := x.rootFinal(ctx)
	if e == nil {
		var added []uint64
		if added, e = x.Observe(ctx, final, id); e == nil && len(added) > 0 {
			slog.Info("shard topology adopted", "shards", added, "rootFinal", final, "horizon", x.d.Topology.Horizon())
		}
	}
	x.report(e)
	for _, id := range x.d.Topology.Manifest().IDs() {
		if !x.static[id] {
			x.ensure(ctx, id)
		}
	}
}

// report logs an adoption error once per distinct message.
func (x *Expander) report(e error) {
	msg := ""
	if e != nil && !errors.Is(e, context.Canceled) {
		msg = e.Error()
	}
	x.mu.Lock()
	changed := msg != x.lastErr
	x.lastErr = msg
	x.mu.Unlock()
	if changed && msg != "" {
		slog.Error("shard topology not advanced; shards wait at the horizon", "error", msg, "horizon", x.d.Topology.Horizon())
	}
}

// ensure runs shard id in this process unless it runs or waits for a retry.
func (x *Expander) ensure(ctx context.Context, id uint64) {
	x.mu.Lock()
	n := x.running[id]
	if n != nil && (n.err == nil || time.Now().Before(n.retry)) {
		x.mu.Unlock()
		return
	}
	k, ok := x.d.Topology.Ordinal(id)
	if !ok {
		x.mu.Unlock()
		return // configured shard not yet on the finalized root
	}
	ep, e := x.endpoint(k)
	if e != nil {
		if n == nil {
			slog.Error("adopted shard cannot start", "shard", id, "error", e)
		}
		x.running[id] = &nested{err: e, retry: time.Now().Add(time.Minute)}
		x.mu.Unlock()
		return
	}
	n = &nested{api: ep.API, stopped: make(chan struct{})}
	x.running[id] = n
	x.mu.Unlock()
	go x.run(ctx, id, ep, n)
}

func (x *Expander) run(ctx context.Context, id uint64, ep Endpoint, n *nested) {
	defer close(n.stopped)
	e := func() error {
		g, e := x.d.Topology.NestedGraph(id, x.cfg.Directory, ep, x.key, x.cfg.Member)
		if e != nil {
			return e
		}
		rt, e := build.Open[core.Node](ctx, g, "node")
		if e != nil {
			return e
		}
		slog.Info("adopted shard started", "shard", id, "p2p", ep.P2P, "api", ep.API)
		e = rt.Use(ctx, func(node core.Node) error { return node.Run(ctx) })
		return errors.Join(e, rt.Close())
	}()
	if ctx.Err() != nil {
		return
	}
	if e == nil {
		e = fmt.Errorf("shard %d stopped", id)
	}
	slog.Error("adopted shard failed; retrying", "shard", id, "error", e)
	x.mu.Lock()
	n.err, n.retry = e, time.Now().Add(5*time.Second)
	x.mu.Unlock()
}

// endpoint derives the listen addresses and seeds of the k-th registered
// shard from the expansion bases.
func (x *Expander) endpoint(k int) (Endpoint, error) {
	ex := x.cfg.Expand
	if ex.P2P == "" || ex.API == "" {
		return Endpoint{}, fmt.Errorf("node has no expansion ports (expand.p2p, expand.api)")
	}
	p2p, e := offsetMultiaddr(ex.P2P, k)
	if e != nil {
		return Endpoint{}, e
	}
	api, e := offsetHostPort(ex.API, k)
	if e != nil {
		return Endpoint{}, e
	}
	seeds := []string{}
	for _, s := range ex.Seeds {
		o, e := offsetMultiaddr(s, k)
		if e != nil {
			return Endpoint{}, e
		}
		seeds = append(seeds, o)
	}
	return Endpoint{P2P: p2p, API: api, Seeds: seeds}, nil
}

// offsetMultiaddr adds k to the tcp port of /ip4/<host>/tcp/<port>[/...].
func offsetMultiaddr(a string, k int) (string, error) {
	parts := strings.Split(a, "/")
	if len(parts) < 5 || parts[3] != "tcp" {
		return "", fmt.Errorf("expansion address %q: want /ip4/<host>/tcp/<port>", a)
	}
	port, e := strconv.Atoi(parts[4])
	if e != nil || port+k > 65535 {
		return "", fmt.Errorf("expansion address %q: port out of range for offset %d", a, k)
	}
	parts[4] = strconv.Itoa(port + k)
	return strings.Join(parts, "/"), nil
}

func offsetHostPort(a string, k int) (string, error) {
	i := strings.LastIndex(a, ":")
	port, e := strconv.Atoi(a[i+1:])
	if i < 0 || e != nil || port+k > 65535 {
		return "", fmt.Errorf("expansion API %q: port out of range for offset %d", a, k)
	}
	return a[:i+1] + strconv.Itoa(port+k), nil
}

// NestedGraph is the graph of shard id adopted at run time on a
// full-verification node whose own directory is dir: the shard follows
// (never signs) with its ledger in dir/shards/<id>, the node's own keystore
// and p2p identity, and the process topology and hub lent under key.
func NestedGraph(mf *Manifest, id uint64, dir string, ep Endpoint, key string) (map[string]any, error) {
	plan, e := BuildPlatformPlan(mf)
	if e != nil {
		return nil, e
	}
	return plan.nestedGraph(id, dir, ep, key, "")
}

func (plan *PlatformPlan) nestedGraph(id uint64, dir string, ep Endpoint, key, member string) (map[string]any, error) {
	sdir := filepath.Join(dir, "shards", fmt.Sprint(id))
	scope := GraphScope{profile: plan.profile}
	s, err := plan.mf.Shard(id)
	if err != nil {
		return nil, err
	}
	if !Governed(plan.mf) && !listed(s, member) {
		member = ""
	}
	p, e := scope.shardGraph(plan.mf, id, member, sdir, ep)
	if e != nil {
		return nil, e
	}
	if e := scope.neighborGraph(p, plan, id, sdir, nil, nil, true); e != nil {
		return nil, e
	}
	for name, v := range plan.profile.Plugins.processPlugins(dir, member != "") {
		p[name] = v
	}
	p["neighbor-hub"] = plugin("shard/attached-hub", map[string]any{"key": key}, nil)
	p["topology"] = plugin("shard/attached-topology", map[string]any{"key": key}, nil)
	// The same plain JSON shapes a node config decodes to.
	raw, e := json.Marshal(p)
	if e != nil {
		return nil, e
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

type attachConfig struct {
	Key string `json:"key"`
}

func attached(key string) (*Expander, error) {
	v, ok := attachments.Load(key)
	if !ok {
		return nil, fmt.Errorf("shard expander %q is not running in this process", key)
	}
	return v.(*Expander), nil
}

func attachedHub(c attachConfig, _ struct{}) (shardcap.NeighborHub, error) {
	x, e := attached(c.Key)
	if e != nil {
		return nil, e
	}
	return x.d.Hub, nil
}

func attachedTopology(c attachConfig, _ struct{}) (shardcap.Topology, error) {
	x, e := attached(c.Key)
	if e != nil {
		return nil, e
	}
	return x.d.Topology, nil
}

// TopologyShard is one shard of GET /v1/shards/topology.
type TopologyShard struct {
	ID          uint64 `json:"id"`
	Activation  uint64 `json:"activation"`
	Genesis     string `json:"genesis,omitempty"`
	ParentBlock []byte `json:"parentBlock,omitempty"`
	Pending     bool   `json:"pending,omitempty"`
	Initial     bool   `json:"initial"`
	// Registered is the root slot of the registering block (created shards).
	Registered *uint64 `json:"registered,omitempty"`
	// API is where this node serves the shard; empty while it does not.
	API   string `json:"api,omitempty"`
	Error string `json:"error,omitempty"`
}

// TopologyView is the node's adopted topology (GET /v1/shards/topology).
type TopologyView struct {
	Platform  string          `json:"platform"`
	RootFinal uint64          `json:"rootFinal"`
	Horizon   uint64          `json:"horizon"`
	Shards    []TopologyShard `json:"shards"`
}

// View reports the adopted topology and where this node serves each shard.
func (x *Expander) View() TopologyView {
	t := x.d.Topology
	mf, regs, horizon := t.Manifest(), t.Registrations(), t.Horizon()
	table, _ := t.Table(0)
	x.mu.Lock()
	defer x.mu.Unlock()
	out := TopologyView{Platform: PlatformHex(mf), RootFinal: x.final, Horizon: horizon, Shards: []TopologyShard{}}
	for _, s := range mf.Shards {
		ts := TopologyShard{ParentBlock: s.ParentBlock, ID: s.ID, Activation: s.Activation, Genesis: hex.EncodeToString([]byte(table[s.ID].Genesis)), Initial: s.Initial()}
		if i := slices.IndexFunc(regs, func(r shardcap.Registration) bool { return r.ID == s.ID }); i >= 0 {
			slot := regs[i].Slot
			ts.Registered = &slot
		}
		if api, ok := x.cfg.Endpoints[strconv.FormatUint(s.ID, 10)]; ok {
			ts.API = api
		} else if n := x.running[s.ID]; n != nil {
			if n.err != nil {
				ts.Error = n.err.Error()
			} else {
				ts.API = n.api
			}
		}
		out.Shards = append(out.Shards, ts)
	}
	for _, r := range regs {
		if !mf.Has(r.ID) {
			slot := r.Slot
			out.Shards = append(out.Shards, TopologyShard{ID: r.ID, Activation: r.Activation, Registered: &slot, Pending: true})
		}
	}
	slices.SortFunc(out.Shards, func(a, b TopologyShard) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

func (x *Expander) Routes() []httpcap.Route {
	return []httpcap.Route{{Pattern: "GET /v1/shards/topology", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(x.View())
	})}}
}

var _ httpcap.RouteProvider = (*Expander)(nil)
