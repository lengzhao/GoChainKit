// Package ops contributes optional operational HTTP routes: liveness,
// readiness and Prometheus text metrics. Routes are read-only and expose no
// chain content; bind the listener to a trusted interface in production.
package ops

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"time"

	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
)

// HeadReader is the cheap committed-head probe. It must not take a state snapshot.
type HeadReader interface {
	core.ProtocolBound
	core.LedgerBound
	Head(context.Context) (core.ID, error)
}

// Config bounds probe work. Zero values select defaults.
type Config struct {
	ProbeTimeout string `json:"probeTimeout"` // default 2s
	// MinPeers makes /readyz fail while the network has fewer peers. It needs
	// the optional network dependency; 0 disables the check.
	MinPeers int `json:"minPeers"`
}

// HeightReader reads a block's height. Protocols with linear heights (kv,
// powkv, composed) provide it; heights stay opaque to core.
type HeightReader interface {
	core.ProtocolBound
	BlockHeight(core.Block) (uint64, error)
}

// Deps: Ledger is required; the rest are optional and their metrics are
// omitted when absent. Height also requires the ledger to read blocks
// (core.ChainStore). Metrics appends an event registry such as observe/metrics.
type Deps struct {
	Ledger  HeadReader         `json:"ledger"`
	Pool    core.Mempool       `json:"pool,omitempty"`
	Network networkcap.Network `json:"network,omitempty"`
	Height  HeightReader       `json:"height,omitempty"`
	Metrics observe.Exporter   `json:"metrics,omitempty"`
}

type Routes struct {
	cfg     Config
	d       Deps
	blocks  core.ChainStore // set with Height
	timeout time.Duration
	started time.Time
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	r := reflect.ValueOf(v)
	return r.Kind() == reflect.Ptr && r.IsNil()
}

func New(c Config, d Deps) (*Routes, error) {
	if isNil(d.Ledger) || d.Ledger.LedgerID() == nil {
		return nil, fmt.Errorf("ops API requires ledger")
	}
	if isNil(d.Pool) {
		d.Pool = nil
	} else if err := core.RequireCompatible(d.Ledger.Protocol(), d.Pool); err != nil {
		return nil, err
	}
	if isNil(d.Network) {
		d.Network = nil
	} else if err := core.RequireCompatible(d.Ledger.Protocol(), d.Network); err != nil {
		return nil, err
	}
	var blocks core.ChainStore
	if isNil(d.Height) {
		d.Height = nil
	} else {
		if err := core.RequireCompatible(d.Ledger.Protocol(), d.Height); err != nil {
			return nil, err
		}
		var ok bool
		if blocks, ok = d.Ledger.(core.ChainStore); !ok {
			return nil, fmt.Errorf("ops API height requires a ledger that reads blocks")
		}
	}
	if isNil(d.Metrics) {
		d.Metrics = nil
	}
	if c.MinPeers < 0 {
		return nil, fmt.Errorf("ops API minPeers must not be negative")
	}
	if c.MinPeers > 0 && d.Network == nil {
		return nil, fmt.Errorf("ops API minPeers requires network")
	}
	t := 2 * time.Second
	if c.ProbeTimeout != "" {
		var err error
		if t, err = time.ParseDuration(c.ProbeTimeout); err != nil || t <= 0 {
			return nil, fmt.Errorf("ops API probeTimeout must be a positive duration")
		}
	}
	return &Routes{cfg: c, d: d, blocks: blocks, timeout: t, started: time.Now()}, nil
}

func (r *Routes) Protocol() core.ProtocolDescriptor { return r.d.Ledger.Protocol() }
func (r *Routes) LedgerID() *core.LedgerIdentity    { return r.d.Ledger.LedgerID() }
func (r *Routes) Routes() []httpcap.Route {
	return []httpcap.Route{
		{Pattern: "GET /healthz", Handler: http.HandlerFunc(r.health)},
		{Pattern: "GET /readyz", Handler: http.HandlerFunc(r.ready)},
		{Pattern: "GET /metrics", Handler: http.HandlerFunc(r.metrics)},
	}
}

func text(w http.ResponseWriter, status int, s string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(s))
}

// health is liveness only: the process serves HTTP. It touches no dependency.
func (r *Routes) health(w http.ResponseWriter, _ *http.Request) { text(w, 200, "ok\n") }

// readiness reports the first failing reason, or "" when ready. Reasons are
// fixed strings; dependency error text is never returned to clients.
func (r *Routes) readiness(ctx context.Context) (reason string, headOK bool) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := r.d.Ledger.Head(ctx); err != nil {
		return "ledger head unavailable", false
	}
	if r.cfg.MinPeers > 0 && len(r.d.Network.Peers()) < r.cfg.MinPeers {
		return "insufficient peers", true
	}
	return "", true
}

func (r *Routes) ready(w http.ResponseWriter, req *http.Request) {
	if reason, _ := r.readiness(req.Context()); reason != "" {
		text(w, 503, "not ready: "+reason+"\n")
		return
	}
	text(w, 200, "ready\n")
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func (r *Routes) metrics(w http.ResponseWriter, req *http.Request) {
	begin := time.Now()
	var b bytes.Buffer
	m := func(kind, name, help string, v float64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n%s %g\n", name, help, name, kind, name, v)
	}
	g := func(name, help string, v float64) { m("gauge", name, help, v) }
	reason, headOK := r.readiness(req.Context())
	g("gochainkit_up", "Process is serving metrics.", 1)
	g("gochainkit_start_time_seconds", "Unix start time of the ops routes.", float64(r.started.Unix()))
	g("gochainkit_ledger_head_readable", "1 when the committed head can be read within the probe timeout.", b2f(headOK))
	g("gochainkit_ready", "1 when /readyz would report ready.", b2f(reason == ""))
	// Pools exposing core.MempoolInspector are read by counters, which never
	// trigger stateful reclassification; others fall back to Candidates.
	if inspector, ok := r.d.Pool.(core.MempoolInspector); ok {
		stats := inspector.Stats()
		g("gochainkit_mempool_transactions", "Transactions currently in the pool.", float64(stats.Transactions))
		g("gochainkit_mempool_deferred_transactions", "Pool transactions last classified as not executable at head.", float64(stats.Deferred))
		g("gochainkit_mempool_bytes", "Encoded bytes held by the pool.", float64(stats.Bytes))
	} else if r.d.Pool != nil {
		ctx, cancel := context.WithTimeout(req.Context(), r.timeout)
		txs, err := r.d.Pool.Candidates(ctx)
		cancel()
		if err == nil {
			g("gochainkit_mempool_transactions", "Transactions currently in the pool.", float64(len(txs)))
		}
	}
	if r.d.Height != nil {
		if h, ok := r.headHeight(req.Context()); ok {
			g("gochainkit_chain_head_height", "Height of the committed canonical head.", float64(h))
		}
	}
	if r.d.Network != nil {
		g("gochainkit_network_peers", "Connected network peers.", float64(len(r.d.Network.Peers())))
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	g("gochainkit_go_goroutines", "Number of goroutines.", float64(runtime.NumGoroutine()))
	g("gochainkit_go_heap_alloc_bytes", "Heap bytes allocated and in use.", float64(ms.HeapAlloc))
	m("counter", "gochainkit_go_gc_cycles_total", "Completed GC cycles.", float64(ms.NumGC))
	if r.d.Metrics != nil {
		_ = r.d.Metrics.WriteMetrics(&b) // bytes.Buffer writes do not fail
	}
	g("gochainkit_scrape_duration_seconds", "Time spent collecting these metrics.", time.Since(begin).Seconds())
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b.Bytes())
}

// headHeight reads the committed head block within the probe timeout.
func (r *Routes) headHeight(ctx context.Context) (uint64, bool) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	id, err := r.d.Ledger.Head(ctx)
	if err != nil {
		return 0, false
	}
	b, err := r.blocks.Block(ctx, id)
	if err != nil {
		return 0, false
	}
	h, err := r.d.Height.BlockHeight(b)
	return h, err == nil
}
