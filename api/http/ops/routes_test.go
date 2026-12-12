package ops

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	metrics "github.com/lengzhao/GoChainKit/api/metrics"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	storage "github.com/lengzhao/GoChainKit/storage"
)

type ledger struct {
	*storage.MemoryStore
	fail bool
}

func (l ledger) Head(ctx context.Context) (core.ID, error) {
	if l.fail {
		return "", errors.New("secret db path")
	}
	return l.MemoryStore.Head(ctx)
}

func routes(t *testing.T, fail bool, cfg Config) (*Routes, error) {
	t.Helper()
	p := testprotocol.New("ops")
	l, e := storage.NewMemory(storage.MemoryConfig{}, storage.Deps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	pool, e := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10, MaxBytes: 1 << 20}, mempool.Deps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	return New(cfg, Deps{Ledger: ledger{l, fail}, Pool: pool})
}

func get(r *Routes, path string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	for _, rt := range r.Routes() {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestProbesAndMetrics(t *testing.T) {
	r, e := routes(t, false, Config{})
	if e != nil {
		t.Fatal(e)
	}
	if w := get(r, "/healthz"); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := get(r, "/readyz"); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	w := get(r, "/metrics")
	body := w.Body.String()
	for _, want := range []string{"gochainkit_ready 1", "gochainkit_ledger_head_readable 1", "gochainkit_mempool_transactions 0", "# TYPE gochainkit_up gauge"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in\n%s", want, body)
		}
	}
	if strings.Contains(body, "gochainkit_network_peers") {
		t.Fatal("network metric without network")
	}
}

func TestNotReadyHidesCause(t *testing.T) {
	r, e := routes(t, true, Config{})
	if e != nil {
		t.Fatal(e)
	}
	if w := get(r, "/healthz"); w.Code != 200 {
		t.Fatal("liveness must not depend on ledger")
	}
	w := get(r, "/readyz")
	if w.Code != 503 || strings.Contains(w.Body.String(), "secret") {
		t.Fatal(w.Code, w.Body)
	}
	if !strings.Contains(get(r, "/metrics").Body.String(), "gochainkit_ready 0") {
		t.Fatal("metrics must show not ready")
	}
}

func TestConfigValidation(t *testing.T) {
	for _, c := range []Config{{MinPeers: -1}, {MinPeers: 1}, {ProbeTimeout: "x"}, {ProbeTimeout: "-1s"}} {
		if _, e := routes(t, false, c); e == nil {
			t.Fatalf("accepted %+v", c)
		}
	}
	if _, e := New(Config{}, Deps{}); e == nil {
		t.Fatal("accepted nil ledger")
	}
}

// inspectedPool fails the test if metrics fall back to Candidates.
type inspectedPool struct {
	core.Mempool
	t *testing.T
}

func (p inspectedPool) Candidates(context.Context) ([]core.Transaction, error) {
	p.t.Error("metrics listed candidates, which may trigger stateful rechecks")
	return nil, nil
}
func (inspectedPool) Stats() core.MempoolStats {
	return core.MempoolStats{Transactions: 7, Deferred: 3, Bytes: 512}
}

type listedPool struct{ core.Mempool }

func (listedPool) Candidates(context.Context) ([]core.Transaction, error) {
	return []core.Transaction{testprotocol.Tx{Label: "a"}, testprotocol.Tx{Label: "b"}}, nil
}

func TestMetricsReadPoolStatsWithoutCandidates(t *testing.T) {
	p := testprotocol.New("ops")
	l, e := storage.NewMemory(storage.MemoryConfig{}, storage.Deps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	inner, e := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10, MaxBytes: 1 << 20}, mempool.Deps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	r, e := New(Config{}, Deps{Ledger: ledger{l, false}, Pool: inspectedPool{inner, t}})
	if e != nil {
		t.Fatal(e)
	}
	body := get(r, "/metrics").Body.String()
	for _, want := range []string{"gochainkit_mempool_transactions 7", "gochainkit_mempool_deferred_transactions 3", "gochainkit_mempool_bytes 512"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in\n%s", want, body)
		}
	}
	r, e = New(Config{}, Deps{Ledger: ledger{l, false}, Pool: listedPool{inner}})
	if e != nil {
		t.Fatal(e)
	}
	body = get(r, "/metrics").Body.String()
	if !strings.Contains(body, "gochainkit_mempool_transactions 2") || strings.Contains(body, "gochainkit_mempool_deferred_transactions") {
		t.Fatalf("pool without stats must fall back to candidates:\n%s", body)
	}
}

type fixedHeight struct{ p core.ProtocolDescriptor }

func (h fixedHeight) Protocol() core.ProtocolDescriptor    { return h.p }
func (fixedHeight) BlockHeight(core.Block) (uint64, error) { return 7, nil }

type headOnly struct{ HeadReader }

type exporter string

func (e exporter) WriteMetrics(w io.Writer) error {
	_, err := io.WriteString(w, string(e))
	return err
}

func TestMetricsHeightAndExporter(t *testing.T) {
	p := testprotocol.New("ops")
	l, e := storage.NewMemory(storage.MemoryConfig{}, storage.Deps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	reg := metrics.New()
	reg.BlockCommitted(observe.SourceProduced)
	r, e := New(Config{}, Deps{Ledger: ledger{l, false}, Height: fixedHeight{p.Protocol()}, Metrics: reg})
	if e != nil {
		t.Fatal(e)
	}
	body := get(r, "/metrics").Body.String()
	for _, want := range []string{"gochainkit_chain_head_height 7", "gochainkit_blocks_produced_total 1", "# TYPE gochainkit_chain_reorg_depth histogram"} {
		if !strings.Contains(body, want+"\n") {
			t.Fatalf("missing %q in\n%s", want, body)
		}
	}
	// Head unavailable: the height sample is omitted, not reported as 0.
	r, e = New(Config{}, Deps{Ledger: ledger{l, true}, Height: fixedHeight{p.Protocol()}, Metrics: exporter("custom_metric 1\n")})
	if e != nil {
		t.Fatal(e)
	}
	body = get(r, "/metrics").Body.String()
	if strings.Contains(body, "gochainkit_chain_head_height") || !strings.Contains(body, "custom_metric 1\n") {
		t.Fatalf("unexpected body\n%s", body)
	}
	if _, e = New(Config{}, Deps{Ledger: headOnly{ledger{l, false}}, Height: fixedHeight{p.Protocol()}}); e == nil {
		t.Fatal("height accepted a ledger that cannot read blocks")
	}
	if _, e = New(Config{}, Deps{Ledger: ledger{l, false}, Height: fixedHeight{core.ProtocolDescriptor{Name: "other", Version: "1", Network: "x"}}}); e == nil {
		t.Fatal("height accepted an incompatible protocol")
	}
}

type files []observe.DataFile

func (f files) DataFiles() []observe.DataFile { return f }

func TestStorageAndProcessResources(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chain.db")
	if e := os.WriteFile(path, make([]byte, 1234), 0600); e != nil {
		t.Fatal(e)
	}
	p := testprotocol.New("ops")
	l, _ := storage.NewMemory(storage.MemoryConfig{}, storage.Deps{Protocol: p})
	missing := files{{Name: "later.db", Path: filepath.Join(dir, "later.db")}}
	r, e := New(Config{}, Deps{Ledger: ledger{l, false}, Storage: []observe.DataFileProvider{files{{Name: "chain.db", Path: path}}, missing}})
	if e != nil {
		t.Fatal(e)
	}
	body := get(r, "/metrics").Body.String()
	if !strings.Contains(body, `gochainkit_storage_file_size_bytes{file="chain.db"} 1234`) || strings.Contains(body, `gochainkit_storage_file_size_bytes{file="later.db"}`) {
		t.Fatalf("file sizes\n%s", body)
	}
	fs := strings.Contains(body, `gochainkit_storage_filesystem_avail_bytes{file="chain.db"}`) && strings.Contains(body, `gochainkit_storage_filesystem_size_bytes{file="later.db"}`)
	if fs != (runtime.GOOS == "linux" || runtime.GOOS == "darwin") {
		t.Fatalf("filesystem metrics on %s\n%s", runtime.GOOS, body)
	}
	if strings.Contains(body, "gochainkit_process_open_fds ") != (runtime.GOOS == "linux") || strings.Contains(body, "gochainkit_process_max_fds ") != (runtime.GOOS == "linux") {
		t.Fatalf("descriptor metrics on %s\n%s", runtime.GOOS, body)
	}

	for _, bad := range []observe.DataFileProvider{files{{Name: "", Path: path}}, files{{Name: "x", Path: "relative.db"}}, files{{Name: "a", Path: path}, {Name: "a", Path: path}}, nil} {
		if _, e := New(Config{}, Deps{Ledger: ledger{l, false}, Storage: []observe.DataFileProvider{bad}}); e == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}
