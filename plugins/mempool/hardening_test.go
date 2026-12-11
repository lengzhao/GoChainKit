package mempool

import (
	"context"
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
)

func executableLabels(t *testing.T, p core.ExecutableMempool) map[string]bool {
	t.Helper()
	txs, err := p.Executable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, tx := range txs {
		out[tx.(testprotocol.Tx).Label] = true
	}
	return out
}

func TestExecutableOmitsDeferred(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 10})
	if err := f.add("ready", ready); err != nil {
		t.Fatal(err)
	}
	if err := f.add("waiting", deferred); err != nil {
		t.Fatal(err)
	}
	if got := executableLabels(t, f.pool); len(got) != 1 || !got["ready"] {
		t.Fatal("executable list includes deferred entries", got)
	}
	if got := f.labels(t); len(got) != 2 {
		t.Fatal("candidates must keep deferred entries for local building", got)
	}
	// After the head moves, the classification used for propagation follows.
	f.protocol.set("waiting", ready)
	f.protocol.set("ready", deferred)
	f.ledger.advance()
	if got := executableLabels(t, f.pool); len(got) != 1 || !got["waiting"] {
		t.Fatal("executable list not reclassified", got)
	}
}

func TestExecutableWithoutClassificationReturnsAll(t *testing.T) {
	format := testprotocol.New("custom")
	p, err := NewMemory(MemoryConfig{MaxTransactions: 4, MaxBytes: 4096}, Deps{Protocol: format})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"a", "b"} {
		if err := p.Add(context.Background(), testprotocol.Tx{Label: l}); err != nil {
			t.Fatal(err)
		}
	}
	if got := executableLabels(t, p.(core.ExecutableMempool)); len(got) != 2 {
		t.Fatal("stateless pool must propagate every entry", got)
	}
}

func TestStatsDoNotRecheck(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 10})
	if err := f.add("ready", ready); err != nil {
		t.Fatal(err)
	}
	if err := f.add("waiting", deferred); err != nil {
		t.Fatal(err)
	}
	f.ledger.advance()
	checks := f.protocol.checks
	stats := f.pool.Stats()
	if f.protocol.checks != checks {
		t.Fatal("stats triggered reclassification")
	}
	if stats.Transactions != 2 || stats.Deferred != 1 || stats.Bytes != f.pool.bytes || stats.Bytes == 0 {
		t.Fatal("stats", stats)
	}
}

func TestRecheckBudgetResumes(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 10, RecheckBudget: 2})
	labels := []string{"t-0", "t-1", "t-2", "t-3", "t-4"}
	for _, l := range labels {
		if err := f.add(l, ready); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range labels {
		f.protocol.set(l, rejected)
	}
	f.ledger.advance()
	want := []int{3, 1, 0}
	for round, left := range want {
		checks := f.protocol.checks
		got := f.labels(t)
		if n := f.protocol.checks - checks; n > 2 {
			t.Fatalf("round %d rechecked %d entries beyond budget 2", round, n)
		}
		// Entries not yet rechecked keep their old classification and stay
		// available; execution disposes of them if built first.
		if len(got) != left {
			t.Fatalf("round %d: %d entries left, want %d: %v", round, len(got), left, got)
		}
	}
	// A further head move with nothing stale costs nothing.
	checks := f.protocol.checks
	f.ledger.advance()
	f.labels(t)
	if f.protocol.checks != checks {
		t.Fatal("empty pool rechecked")
	}
}

// TestRecheckBudgetIsFair checks that under constant head movement the budget
// rotates over the pool instead of rechecking the oldest entries forever.
func TestRecheckBudgetIsFair(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 10, RecheckBudget: 2})
	for i := range 6 {
		if err := f.add(fmt.Sprintf("t-%d", i), ready); err != nil {
			t.Fatal(err)
		}
	}
	f.protocol.set("t-5", rejected)
	for range 3 {
		f.ledger.advance()
		f.labels(t)
	}
	if got := f.labels(t); got["t-5"] {
		t.Fatal("newest entry starved by the recheck budget")
	}
}

func TestRecheckBudgetConfig(t *testing.T) {
	format := testprotocol.New("custom")
	if _, err := NewMemory(MemoryConfig{MaxTransactions: 2, MaxBytes: 1, RecheckBudget: -1}, Deps{Protocol: format}); err == nil {
		t.Fatal("negative recheck budget accepted")
	}
	p, err := NewMemory(MemoryConfig{MaxTransactions: 2, MaxBytes: 1}, Deps{Protocol: format})
	if err != nil || p.(*pool).cfg.RecheckBudget != defaultRecheck {
		t.Fatal("default recheck budget", err)
	}
}
