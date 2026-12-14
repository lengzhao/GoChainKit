package mempool

import (
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
)

func gapped(sender string, gap uint64) verdict {
	return verdict{admission: core.Admission{Sender: sender, Gap: gap, Deferred: gap > 0}}
}

func order(t *testing.T, txs []core.Transaction) []string {
	t.Helper()
	out := make([]string, len(txs))
	for i, tx := range txs {
		out[i] = tx.(testprotocol.Tx).Label
	}
	return out
}

// A sender's successors whose predecessors are all pooled are propagated and
// ordered after the executable entries, by distance from the head nonce, so
// any member can include a sender's whole run in one block (shard 04).
func TestPooledSuccessorsPropagateInNonceOrder(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 32, MaxDeferred: 16})
	for _, c := range []struct {
		label string
		v     verdict
	}{
		{"a2", gapped("a", 2)}, // arrives before its predecessors
		{"a0", gapped("a", 0)},
		{"b1", gapped("b", 1)}, // b's head nonce is not pooled: cannot execute
		{"a1", gapped("a", 1)},
		{"c0", gapped("c", 0)},
		{"poor", verdict{admission: core.Admission{Sender: "d", Deferred: true}}}, // gap 0, deferred for balance
		{"d1", gapped("d", 1)},
	} {
		if err := f.add(c.label, c.v); err != nil {
			t.Fatal(err)
		}
	}
	exec, err := f.pool.Executable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := order(t, exec), []string{"a0", "c0", "a1", "a2"}; !equal(got, want) {
		t.Fatalf("executable %v, want %v", got, want)
	}
	cand, err := f.pool.Candidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Candidates keep every entry; those that cannot execute next go last.
	if got, want := order(t, cand), []string{"a0", "c0", "a1", "a2", "b1", "poor", "d1"}; !equal(got, want) {
		t.Fatalf("candidates %v, want %v", got, want)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Repeated deliveries of a pooled transaction skip admission entirely.
func TestKnownTransactionSkipsAdmission(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 4})
	if err := f.add("x", ready); err != nil {
		t.Fatal(err)
	}
	before := f.protocol.checks
	for range 5 {
		if err := f.pool.Add(context.Background(), testprotocol.Tx{Label: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if f.protocol.checks != before {
		t.Fatalf("admission ran %d more times for a pooled transaction", f.protocol.checks-before)
	}
}
