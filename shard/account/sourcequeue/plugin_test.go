package sourcequeue_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	q "github.com/lengzhao/GoChainKit/contract/buildqueue"
	"github.com/lengzhao/GoChainKit/contract/settlement"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	_ "github.com/lengzhao/GoChainKit/shard/account/sourcequeue"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
	cc "github.com/lengzhao/vm/cap/compiler"
)

type compiler struct{}

func (compiler) Build(context.Context, q.Profile, string) ([]byte, error) {
	return nil, &cc.SourceError{Code: cc.SourceSyntax, Cause: errors.New("syntax")}
}

type wrapper struct {
	inner q.Builder
	calls atomic.Int32
}

func (w *wrapper) Build(ctx context.Context, p q.Profile, s string) ([]byte, error) {
	w.calls.Add(1)
	return w.inner.Build(ctx, p, s)
}
func init() {
	pluginkit.Register("test/source-compiler", func() (q.Builder, error) { return compiler{}, nil })
	pluginkit.Register("test/source-wrapper", func(_ struct{}, d struct {
		Inner q.Builder `json:"inner"`
	}) (*wrapper, error) {
		return &wrapper{inner: d.Inner}, nil
	})
}

func TestExternalBuilderComposition(t *testing.T) {
	t.Setenv("GCK_WORKER", "")
	graph := map[string]any{
		"compiler": map[string]any{"use": "test/source-compiler"},
		"one":      map[string]any{"use": "test/source-wrapper", "deps": map[string]any{"inner": "compiler"}},
		"two":      map[string]any{"use": "test/source-wrapper", "deps": map[string]any{"inner": "one"}},
		"jobs":     map[string]any{"use": "shard/account/buildqueue", "config": map[string]any{"limit": 512, "workers": 1, "maxRecords": 4, "timeout": "2s", "retry": "10ms"}, "deps": map[string]any{"builder": "two"}},
		"resolver": map[string]any{"use": "shard/account/sourcequeue", "deps": map[string]any{"queue": "jobs"}},
	}
	resolver, result, err := build.Build[account.SourceResolver](t.Context(), graph, "resolver")
	if err != nil {
		t.Fatal(err)
	}
	queue, ok := build.GetByID[core.Lifecycle](result, "jobs")
	if !ok {
		t.Fatal("missing queue lifecycle")
	}
	rec := account.SourceRecord{Publication: account.Publication{Source: []byte("broken"), Compiler: [32]byte{1}, Runtime: [32]byte{2}}}
	cold, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := resolver.Resolve(cold, "chain", 1, rec); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("offline queue started: %v", err)
	}
	if err := queue.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := resolver.Resolve(t.Context(), "chain", 1, rec)
	if err != nil || got.Status != account.Rejected || got.Code != uint64(settlement.Syntax) {
		t.Fatalf("result %+v: %v", got, err)
	}
	stop, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	if err := queue.Stop(stop); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two"} {
		w, ok := build.GetByID[*wrapper](result, id)
		if !ok || w.calls.Load() != 1 {
			t.Fatalf("wrapper %s not used exactly once", id)
		}
	}
	delete(graph["jobs"].(map[string]any), "deps")
	if _, _, err := build.Build[account.SourceResolver](t.Context(), graph, "resolver"); err == nil {
		t.Fatal("missing builder accepted")
	}
}
