package mempool

import (
	"context"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/mempool/compact"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
	"github.com/lengzhao/pluginkit/build"
	"github.com/lengzhao/pluginkit/config"
)

func TestCompactGraph(t *testing.T) {
	graph := map[string]any{
		"protocol": config.PluginUse{Use: "protocol/pool-test"},
		"priority": config.PluginUse{Use: "mempool/compact", Config: map[string]any{"maxAge": "1s"}},
		"pool":     config.PluginUse{Use: "mempool/memory", Config: map[string]any{"maxTransactions": 4, "maxBytes": 4096}, Deps: map[string]any{"protocol": "protocol", "policy": "priority"}},
	}
	ctx := context.Background()
	p, _, err := build.Build[core.Mempool](ctx, graph, "pool")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"longer", "a", "b"} {
		if err := p.Add(ctx, testprotocol.Tx{Label: id}); err != nil {
			t.Fatal(err)
		}
	}
	txs, err := p.Candidates(ctx)
	if err != nil || !equal(order(t, txs), []string{"a", "b", "longer"}) {
		t.Fatalf("got %v %v", txs, err)
	}
	graph["priority"] = config.PluginUse{Use: "mempool/compact", Config: map[string]any{"maxAge": "-1s"}}
	if _, _, err := build.Build[core.Mempool](ctx, graph, "pool"); err == nil {
		t.Fatal("accepted negative age")
	}
}

func TestCompactDeferredAndNonceOrder(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 5, MaxDeferred: 2})
	f.pool.policy = compact.Compact{MaxAge: time.Second}
	for _, v := range []struct {
		label   string
		verdict verdict
	}{
		{"long-predecessor", gapped("a", 0)}, {"x", gapped("a", 1)}, {"far", gapped("b", 6)}, {"near", gapped("b", 2)},
	} {
		if err := f.add(v.label, v.verdict); err != nil {
			t.Fatal(err)
		}
	}
	txs, err := f.pool.Candidates(context.Background())
	if err != nil || !equal(order(t, txs), []string{"long-predecessor", "x", "near"}) {
		t.Fatalf("got %v %v", txs, err)
	}
	f.clock = f.clock.Add(time.Second)
	if got := f.labels(t); len(got) != 1 || !got["long-predecessor"] {
		t.Fatal(got)
	}
}
