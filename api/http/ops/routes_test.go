package ops

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
	"github.com/lengzhao/GoChainKit/plugins/mempool"
	"github.com/lengzhao/GoChainKit/plugins/storage"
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
