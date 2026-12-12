// Package metrics implements the cap/observe sinks with lock-free counters and
// bounded label sets, rendered in the Prometheus text exposition format. It has
// no third-party dependencies; one Registry is shared by every reporting
// component of a node and by the ops metrics route.
package metrics

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lengzhao/GoChainKit/cap/observe"
)

// MaxHTTPSeries bounds distinct (route, method, status) combinations. Further
// combinations are folded into route "other", so a misbehaving route provider
// cannot grow the registry without bound.
const MaxHTTPSeries = 512

var (
	reorgBuckets = []float64{1, 2, 3, 5, 10, 20, 50, 100}
	httpBuckets  = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	rejectLabels = []string{observe.RejectInvalid, observe.RejectUnknownParent, observe.RejectDuplicate, observe.RejectConflict, observe.RejectForkDepth, observe.RejectWeakBranch, observe.RejectSideLimit, observe.RejectPeerQuota}
	storeLabels  = []string{observe.StorageRead, observe.StorageCommit}
	poolLabels   = []string{observe.MempoolFull, observe.MempoolInvalid}
	adminClasses = []string{observe.AdminRead, observe.AdminMutation, observe.AdminUnauthenticated}
	adminStatus  = []string{observe.AdminOK, observe.AdminDenied, observe.AdminClientError, observe.AdminServerError, observe.AdminAuditUnavailable}
	httpMethods  = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "OPTIONS": true}
)

// histogram is a fixed-bucket histogram; counts are per bucket, not cumulative.
type histogram struct {
	bounds []float64
	counts []atomic.Uint64 // len(bounds)+1, last is +Inf
	sum    atomic.Uint64   // float64 bits
}

func newHistogram(bounds []float64) *histogram {
	return &histogram{bounds: bounds, counts: make([]atomic.Uint64, len(bounds)+1)}
}
func (h *histogram) observe(v float64) {
	i, _ := slices.BinarySearch(h.bounds, v)
	h.counts[i].Add(1)
	for {
		old := h.sum.Load()
		if h.sum.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+v)) {
			return
		}
	}
}

type httpKey struct {
	route, method string
	status        int
}
type routeKey struct{ route, method string }

// Registry implements every cap/observe sink. The zero value is not usable;
// call New. All methods are safe for concurrent use.
type Registry struct {
	produced, imported, reorgs atomic.Uint64
	reorgDepth                 *histogram
	rejected                   []atomic.Uint64 // indexed like rejectLabels
	storage                    []atomic.Uint64 // indexed like storeLabels
	pool                       []atomic.Uint64 // indexed like poolLabels

	httpMu       sync.RWMutex
	httpRequests map[httpKey]*atomic.Uint64
	httpLatency  map[routeKey]*histogram

	syncMu                  sync.Mutex
	syncReported, syncKnown bool
	syncLocal, syncBest     uint64

	// Consensus extensions; rendered only after the first report so nodes
	// running another engine do not export misleading zeros.
	authorityMu                    sync.Mutex
	authorityReported              bool
	slotsSigned, slotsMissed, runs uint64
	workReported                   atomic.Bool
	work                           atomic.Uint64 // float64 bits

	// Admin listener; rendered only after the first report so nodes without
	// an admin endpoint export nothing. Indexed [class*len(adminStatus)+status].
	adminReported   atomic.Bool
	admin           []atomic.Uint64
	adminAuditKnown atomic.Bool
	adminAuditSize  atomic.Int64
}

func New() *Registry {
	return &Registry{
		reorgDepth:   newHistogram(reorgBuckets),
		rejected:     make([]atomic.Uint64, len(rejectLabels)),
		storage:      make([]atomic.Uint64, len(storeLabels)),
		pool:         make([]atomic.Uint64, len(poolLabels)),
		admin:        make([]atomic.Uint64, len(adminClasses)*len(adminStatus)),
		httpRequests: map[httpKey]*atomic.Uint64{},
		httpLatency:  map[routeKey]*histogram{},
	}
}

func inc(counters []atomic.Uint64, labels []string, v string) {
	if i := slices.Index(labels, v); i >= 0 {
		counters[i].Add(1)
	}
}

func (r *Registry) BlockCommitted(source string) {
	switch source {
	case observe.SourceProduced:
		r.produced.Add(1)
	case observe.SourceImported:
		r.imported.Add(1)
	}
}
func (r *Registry) Reorg(depth int) {
	if depth <= 0 {
		return
	}
	r.reorgs.Add(1)
	r.reorgDepth.observe(float64(depth))
}
func (r *Registry) BlockRejected(reason string)   { inc(r.rejected, rejectLabels, reason) }
func (r *Registry) StorageError(op string)        { inc(r.storage, storeLabels, op) }
func (r *Registry) MempoolRejected(reason string) { inc(r.pool, poolLabels, reason) }

// NormalizeMethod maps a request method onto the bounded label set.
func NormalizeMethod(m string) string {
	if httpMethods[m] {
		return m
	}
	return "other"
}

func (r *Registry) HTTPRequest(route, method string, status int, elapsed time.Duration) {
	method = NormalizeMethod(method)
	if status < 100 || status > 599 {
		status = 0
	}
	k := httpKey{route, method, status}
	r.httpMu.RLock()
	c, h := r.httpRequests[k], r.httpLatency[routeKey{route, method}]
	r.httpMu.RUnlock()
	if c == nil || h == nil {
		r.httpMu.Lock()
		if _, ok := r.httpRequests[k]; !ok && len(r.httpRequests) >= MaxHTTPSeries {
			k.route = "other"
		}
		if c = r.httpRequests[k]; c == nil {
			c = new(atomic.Uint64)
			r.httpRequests[k] = c
		}
		rk := routeKey{k.route, method}
		if h = r.httpLatency[rk]; h == nil {
			h = newHistogram(httpBuckets)
			r.httpLatency[rk] = h
		}
		r.httpMu.Unlock()
	}
	c.Add(1)
	h.observe(elapsed.Seconds())
}

func (r *Registry) SyncStatus(local, best uint64, known bool) {
	r.syncMu.Lock()
	r.syncReported, r.syncKnown, r.syncLocal, r.syncBest = true, known, local, best
	r.syncMu.Unlock()
}

// AuthoritySlot implements observe.AuthorityObserver. A signed slot resets the
// consecutive-missed run.
func (r *Registry) AuthoritySlot(signed bool) {
	r.authorityMu.Lock()
	r.authorityReported = true
	if signed {
		r.slotsSigned++
		r.runs = 0
	} else {
		r.slotsMissed++
		r.runs++
	}
	r.authorityMu.Unlock()
}

// WorkDifficulty implements observe.WorkObserver; non-finite or negative
// values are ignored.
func (r *Registry) WorkDifficulty(expectedHashes float64) {
	if math.IsNaN(expectedHashes) || math.IsInf(expectedHashes, 0) || expectedHashes < 0 {
		return
	}
	r.work.Store(math.Float64bits(expectedHashes))
	r.workReported.Store(true)
}

// AdminRequest implements observe.AdminObserver; unknown labels are ignored.
func (r *Registry) AdminRequest(class, status string) {
	c, s := slices.Index(adminClasses, class), slices.Index(adminStatus, status)
	if c < 0 || s < 0 {
		return
	}
	r.admin[c*len(adminStatus)+s].Add(1)
	r.adminReported.Store(true)
}

// AdminAuditBytes implements observe.AdminObserver.
func (r *Registry) AdminAuditBytes(size int64) {
	r.adminAuditSize.Store(size)
	r.adminAuditKnown.Store(true)
}

// Snapshot accessors for tests and embedding applications.
func (r *Registry) Produced() uint64 { return r.produced.Load() }
func (r *Registry) Imported() uint64 { return r.imported.Load() }
func (r *Registry) Reorgs() uint64   { return r.reorgs.Load() }

func escape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}
func labels(kv ...string) string {
	if len(kv) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, kv[i], escape(kv[i+1]))
	}
	b.WriteByte('}')
	return b.String()
}
func num(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

type writer struct{ *bufio.Writer }

func (w writer) header(name, kind, help string) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}
func (w writer) sample(name, lbl string, v float64) { fmt.Fprintf(w, "%s%s %s\n", name, lbl, num(v)) }
func (w writer) histogram(name string, h *histogram, kv ...string) {
	var cum uint64
	for i, b := range h.bounds {
		cum += h.counts[i].Load()
		w.sample(name+"_bucket", labels(append(slices.Clone(kv), "le", num(b))...), float64(cum))
	}
	cum += h.counts[len(h.bounds)].Load()
	w.sample(name+"_bucket", labels(append(slices.Clone(kv), "le", "+Inf")...), float64(cum))
	w.sample(name+"_sum", labels(kv...), math.Float64frombits(h.sum.Load()))
	w.sample(name+"_count", labels(kv...), float64(cum))
}

// WriteMetrics implements observe.Exporter. Series are emitted in a stable
// order. Counters are read individually, so one scrape is not an atomic
// snapshot across metrics.
func (r *Registry) WriteMetrics(out io.Writer) error {
	w := writer{bufio.NewWriter(out)}
	w.header("gochainkit_blocks_produced_total", "counter", "Blocks built by this node and durably committed.")
	w.sample("gochainkit_blocks_produced_total", "", float64(r.produced.Load()))
	w.header("gochainkit_blocks_imported_total", "counter", "Blocks received from peers and durably stored, canonical or not.")
	w.sample("gochainkit_blocks_imported_total", "", float64(r.imported.Load()))
	w.header("gochainkit_blocks_rejected_total", "counter", "Blocks refused by import, by coarse reason.")
	for i, l := range rejectLabels {
		w.sample("gochainkit_blocks_rejected_total", labels("reason", l), float64(r.rejected[i].Load()))
	}
	w.header("gochainkit_chain_reorgs_total", "counter", "Canonical switches that detached at least one block.")
	w.sample("gochainkit_chain_reorgs_total", "", float64(r.reorgs.Load()))
	w.header("gochainkit_chain_reorg_depth", "histogram", "Detached blocks per canonical switch.")
	w.histogram("gochainkit_chain_reorg_depth", r.reorgDepth)
	w.header("gochainkit_storage_errors_total", "counter", "Storage backend failures by operation.")
	for i, l := range storeLabels {
		w.sample("gochainkit_storage_errors_total", labels("op", l), float64(r.storage[i].Load()))
	}
	w.header("gochainkit_mempool_rejected_total", "counter", "Transactions refused by pool admission, by coarse reason.")
	for i, l := range poolLabels {
		w.sample("gochainkit_mempool_rejected_total", labels("reason", l), float64(r.pool[i].Load()))
	}

	r.syncMu.Lock()
	reported, known, local, best := r.syncReported, r.syncKnown, r.syncLocal, r.syncBest
	r.syncMu.Unlock()
	if reported {
		w.header("gochainkit_sync_local_height", "gauge", "Canonical height as seen by the sync service.")
		w.sample("gochainkit_sync_local_height", "", float64(local))
	}
	if reported && known {
		gap := uint64(0)
		if best > local {
			gap = best - local
		}
		w.header("gochainkit_sync_best_peer_height", "gauge", "Highest canonical height claimed by a connected peer (unauthenticated).")
		w.sample("gochainkit_sync_best_peer_height", "", float64(best))
		w.header("gochainkit_sync_gap_blocks", "gauge", "Best peer height minus local height, floored at 0.")
		w.sample("gochainkit_sync_gap_blocks", "", float64(gap))
	}

	r.authorityMu.Lock()
	authority, signed, missed, run := r.authorityReported, r.slotsSigned, r.slotsMissed, r.runs
	r.authorityMu.Unlock()
	if authority {
		w.header("gochainkit_poa_slots_signed_total", "counter", "Slots assigned to the local authority for which it signed a block.")
		w.sample("gochainkit_poa_slots_signed_total", "", float64(signed))
		w.header("gochainkit_poa_slots_missed_total", "counter", "Slots assigned to the local authority that ended without its signature.")
		w.sample("gochainkit_poa_slots_missed_total", "", float64(missed))
		w.header("gochainkit_poa_consecutive_missed_slots", "gauge", "Assigned slots missed in a row since the last signed one.")
		w.sample("gochainkit_poa_consecutive_missed_slots", "", float64(run))
	}
	if r.workReported.Load() {
		w.header("gochainkit_pow_difficulty", "gauge", "Proof-of-work of the committed head: expected hashes to seal it.")
		w.sample("gochainkit_pow_difficulty", "", math.Float64frombits(r.work.Load()))
	}

	if r.adminReported.Load() {
		w.header("gochainkit_admin_requests_total", "counter", "Admin listener requests by class (read, mutation, unauthenticated) and outcome.")
		for c, cl := range adminClasses {
			for i, st := range adminStatus {
				w.sample("gochainkit_admin_requests_total", labels("class", cl, "status", st), float64(r.admin[c*len(adminStatus)+i].Load()))
			}
		}
	}
	if r.adminAuditKnown.Load() {
		w.header("gochainkit_admin_audit_file_bytes", "gauge", "Size of the active admin audit file.")
		w.sample("gochainkit_admin_audit_file_bytes", "", float64(r.adminAuditSize.Load()))
	}

	r.httpMu.RLock()
	keys := make([]httpKey, 0, len(r.httpRequests))
	for k := range r.httpRequests {
		keys = append(keys, k)
	}
	rkeys := make([]routeKey, 0, len(r.httpLatency))
	for k := range r.httpLatency {
		rkeys = append(rkeys, k)
	}
	r.httpMu.RUnlock()
	slices.SortFunc(keys, func(a, b httpKey) int {
		return strings.Compare(a.route+" "+a.method+" "+strconv.Itoa(a.status), b.route+" "+b.method+" "+strconv.Itoa(b.status))
	})
	slices.SortFunc(rkeys, func(a, b routeKey) int { return strings.Compare(a.route+" "+a.method, b.route+" "+b.method) })
	if len(keys) > 0 {
		w.header("gochainkit_http_requests_total", "counter", "Completed HTTP requests by route template, method and status.")
		r.httpMu.RLock()
		for _, k := range keys {
			w.sample("gochainkit_http_requests_total", labels("route", k.route, "method", k.method, "status", strconv.Itoa(k.status)), float64(r.httpRequests[k].Load()))
		}
		r.httpMu.RUnlock()
		w.header("gochainkit_http_request_duration_seconds", "histogram", "HTTP request latency by route template and method.")
		for _, k := range rkeys {
			r.httpMu.RLock()
			h := r.httpLatency[k]
			r.httpMu.RUnlock()
			w.histogram("gochainkit_http_request_duration_seconds", h, "route", k.route, "method", k.method)
		}
	}
	return w.Flush()
}

var (
	_ observe.ChainObserver     = (*Registry)(nil)
	_ observe.StorageObserver   = (*Registry)(nil)
	_ observe.MempoolObserver   = (*Registry)(nil)
	_ observe.HTTPObserver      = (*Registry)(nil)
	_ observe.SyncObserver      = (*Registry)(nil)
	_ observe.Exporter          = (*Registry)(nil)
	_ observe.AuthorityObserver = (*Registry)(nil)
	_ observe.WorkObserver      = (*Registry)(nil)
	_ observe.AdminObserver     = (*Registry)(nil)
)
