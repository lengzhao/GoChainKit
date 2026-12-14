package builder

import (
	"context"
	"errors"
	selector "github.com/lengzhao/GoChainKit/builder/selector"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
	pool "github.com/lengzhao/GoChainKit/mempool"
	store "github.com/lengzhao/GoChainKit/storage"
	"testing"
	"time"
)

type failingExecutor struct {
	core.Executor
	err error
}

func (e failingExecutor) Execute(context.Context, core.StateReader, core.Block) (core.ExecutionResult, error) {
	return core.ExecutionResult{}, e.err
}
func TestBuildCustomFormatWithoutRemoving(t *testing.T) {
	ctx := context.Background()
	protocol := testprotocol.New("custom")
	s, err := store.NewMemory(store.MemoryConfig{}, store.Deps{Protocol: protocol})
	if err != nil {
		t.Fatal(err)
	}
	p, err := pool.NewMemory(pool.MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, pool.Deps{Protocol: protocol})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Add(ctx, testprotocol.Tx{Label: "custom", Body: []byte("body")}); err != nil {
		t.Fatal(err)
	}
	selection, err := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: protocol})
	if err != nil {
		t.Fatal(err)
	}
	deps := Deps{Protocol: protocol, Pool: p, Ledger: s, Selector: selection, Executor: testprotocol.Executor{P: protocol}}
	b, err := NewBasic(BasicConfig{MaxTransactionBytes: 4096}, deps)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := s.Head(ctx)
	block, result, err := b.Build(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	frame := block.(testprotocol.Frame)
	if frame.Revision != 1 || frame.Ancestor != head || len(frame.Records) != 1 || result.BlockID != block.ID() {
		t.Fatal("bad candidate")
	}
	remaining, err := p.Candidates(ctx)
	if err != nil || len(remaining) != 1 {
		t.Fatal("removed before commit", err)
	}
	failure := errors.New("executor failure")
	deps.Executor = failingExecutor{deps.Executor, failure}
	b, err = NewBasic(BasicConfig{MaxTransactionBytes: 4096}, deps)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Build(ctx, head); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	deps.Executor = testprotocol.Executor{P: testprotocol.New("other")}
	if _, err := NewBasic(BasicConfig{MaxTransactionBytes: 4096}, deps); err == nil {
		t.Fatal("accepted incompatible executor")
	}
}

type deferringExecutor struct {
	core.Executor
	calls *int
}

// Execute defers the first "junk" record, as an executor does for inputs that
// are not available in state.
func (e deferringExecutor) Execute(ctx context.Context, s core.StateReader, b core.Block) (core.ExecutionResult, error) {
	*e.calls++
	for _, tx := range b.(testprotocol.Frame).Records {
		if tx.Label == "junk" {
			return core.ExecutionResult{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionDeferred, Cause: errors.New("input unavailable")}
		}
	}
	return e.Executor.Execute(ctx, s, b)
}

// Regression (security review GCK-1 H-4): a pool full of never-executable but
// statelessly valid transactions made every Build re-draft and re-execute the
// proposal once per candidate (quadratic work), stalling block production.
func TestBuildBoundsDeferredRetries(t *testing.T) {
	ctx := context.Background()
	protocol := testprotocol.New("deferred")
	s, _ := store.NewMemory(store.MemoryConfig{}, store.Deps{Protocol: protocol})
	p, _ := pool.NewMemory(pool.MemoryConfig{MaxTransactions: 1000, MaxBytes: 1 << 20}, pool.Deps{Protocol: protocol})
	if err := p.Add(ctx, testprotocol.Tx{Label: "good", Body: []byte("first")}); err != nil {
		t.Fatal(err)
	}
	for i := range 500 {
		if err := p.Add(ctx, testprotocol.Tx{Label: "junk", Body: []byte{byte(i), byte(i >> 8)}}); err != nil {
			t.Fatal(err)
		}
	}
	selection, _ := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: protocol})
	calls := 0
	deps := Deps{Protocol: protocol, Pool: p, Ledger: s, Selector: selection, Executor: deferringExecutor{testprotocol.Executor{P: protocol}, &calls}}
	b, err := NewBasic(BasicConfig{MaxTransactionBytes: 1 << 20, MaxSkips: 8}, deps)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := s.Head(ctx)
	block, _, err := b.Build(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	if calls > 2*8+2 {
		t.Fatalf("Build executed %d times", calls)
	}
	if records := block.(testprotocol.Frame).Records; len(records) != 1 || records[0].Label != "good" {
		t.Fatalf("executable prefix not kept: %v", records)
	}
	remaining, _ := p.Candidates(ctx)
	if len(remaining) != 501 {
		t.Fatalf("deferred candidates must stay pooled, have %d", len(remaining))
	}
	if _, err = NewBasic(BasicConfig{MaxTransactionBytes: 1, MaxSkips: -1}, deps); err == nil {
		t.Fatal("negative maxSkips accepted")
	}
}

func TestBuildCapsTransactionCount(t *testing.T) {
	ctx := context.Background()
	protocol := testprotocol.New("custom")
	s, err := store.NewMemory(store.MemoryConfig{}, store.Deps{Protocol: protocol})
	if err != nil {
		t.Fatal(err)
	}
	p, err := pool.NewMemory(pool.MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, pool.Deps{Protocol: protocol})
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"a", "b", "c"} {
		if err := p.Add(ctx, testprotocol.Tx{Label: "custom", Body: []byte(body)}); err != nil {
			t.Fatal(err)
		}
	}
	selection, err := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: protocol})
	if err != nil {
		t.Fatal(err)
	}
	deps := Deps{Protocol: protocol, Pool: p, Ledger: s, Selector: selection, Executor: testprotocol.Executor{P: protocol}}
	if _, err = NewBasic(BasicConfig{MaxTransactionBytes: 4096, MaxTransactions: -1}, deps); err == nil {
		t.Fatal("accepted negative count")
	}
	b, err := NewBasic(BasicConfig{MaxTransactionBytes: 4096, MaxTransactions: 2}, deps)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := s.Head(ctx)
	block, _, err := b.Build(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(block.(testprotocol.Frame).Records); n != 2 {
		t.Fatalf("selected %d transactions, want 2", n)
	}
}

type slowExecutor struct {
	deferringExecutor
	delay time.Duration
}

func (e slowExecutor) Execute(ctx context.Context, s core.StateReader, b core.Block) (core.ExecutionResult, error) {
	time.Sleep(e.delay)
	return e.deferringExecutor.Execute(ctx, s, b)
}

// A slot-based producer must seal inside its slot: once the build budget is
// spent, retries stop skipping one candidate at a time (shard 04).
func TestBuildRespectsTimeBudget(t *testing.T) {
	ctx := context.Background()
	protocol := testprotocol.New("budget")
	s, _ := store.NewMemory(store.MemoryConfig{}, store.Deps{Protocol: protocol})
	p, _ := pool.NewMemory(pool.MemoryConfig{MaxTransactions: 100, MaxBytes: 1 << 20}, pool.Deps{Protocol: protocol})
	if err := p.Add(ctx, testprotocol.Tx{Label: "good", Body: []byte("first")}); err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		if err := p.Add(ctx, testprotocol.Tx{Label: "junk", Body: []byte{byte(i)}}); err != nil {
			t.Fatal(err)
		}
	}
	selection, _ := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: protocol})
	calls := 0
	deps := Deps{Protocol: protocol, Pool: p, Ledger: s, Selector: selection, Executor: slowExecutor{deferringExecutor{testprotocol.Executor{P: protocol}, &calls}, 20 * time.Millisecond}}
	b, err := NewBasic(BasicConfig{MaxTransactionBytes: 1 << 20, MaxSkips: 32, MaxBuildTime: "50ms"}, deps)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := s.Head(ctx)
	start := time.Now()
	block, _, err := b.Build(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	// Without the budget this takes 33 executions (≈ 660 ms).
	if took := time.Since(start); calls > 4 || took > 200*time.Millisecond {
		t.Fatalf("build ran %d executions in %s", calls, took)
	}
	if records := block.(testprotocol.Frame).Records; len(records) != 1 || records[0].Label != "good" {
		t.Fatalf("executable prefix not kept: %v", records)
	}
	if _, err = NewBasic(BasicConfig{MaxTransactionBytes: 1, MaxBuildTime: "soon"}, deps); err == nil {
		t.Fatal("invalid maxBuildTime accepted")
	}
}
