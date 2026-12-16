package neighbor

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

func pluginLayout() *shardcap.Layout {
	return &shardcap.Layout{Shard: self, Delay: 3, PairMessages: 1, Chains: shardcap.Table([]uint64{0, 0}, []core.ID{core.ID(make([]byte, 32)), core.ID(make([]byte, 32))})}
}

func TestServiceConfig(t *testing.T) {
	f := newFixture(0)
	deps := ServiceDeps{Verifier: f.v, Backend: backend.NewMemory()}
	for name, c := range map[string]ServiceConfig{
		"no layout":     {Endpoints: map[string][]string{"1": {"http://x"}}},
		"not neighbor":  {Layout: pluginLayout(), Endpoints: map[string][]string{"1": {"http://x"}, "5": {"http://y"}}},
		"no endpoints":  {Layout: pluginLayout()},
		"bad url":       {Layout: pluginLayout(), Endpoints: map[string][]string{"1": {"ftp://x"}}},
		"bad interval":  {Layout: pluginLayout(), Endpoints: map[string][]string{"1": {"http://x"}}, Interval: "-1s"},
		"invalid shard": {Layout: pluginLayout(), Endpoints: map[string][]string{"zero": {"http://x"}}},
	} {
		if _, e := NewService(c, deps); e == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, e := NewService(ServiceConfig{Layout: pluginLayout(), Endpoints: map[string][]string{"1": {"http://x"}}}, ServiceDeps{Verifier: f.v}); e == nil {
		t.Fatal("missing backend accepted")
	}
}

func TestServiceLazyStartAndPrefetch(t *testing.T) {
	f := newFixture(5)
	srv := httptest.NewServer(Handler(Static(map[uint64]Serving{nbr: f.a}), 2))
	defer srv.Close()
	svc, e := NewService(ServiceConfig{Layout: pluginLayout(), Endpoints: map[string][]string{"1": {srv.URL}}, Interval: "5ms"}, ServiceDeps{Verifier: f.v, Backend: backend.NewMemory()})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A query before Start opens the archive (ledger recovery runs first).
	if _, e := svc.Reference(ctx, nbr, 1); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("before prefetch: %v", e)
	}
	if svc.Sync() == nil || svc.Start(ctx) != nil {
		t.Fatal("lazy start")
	}
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		id, e := svc.Reference(ctx, nbr, 5)
		if e == nil {
			if id != f.a.canon[5] {
				t.Fatal("wrong reference")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("prefetch never reached slot 5: %v", e)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if e := svc.VerifyReference(ctx, nbr, 5, f.a.canon[5], f.a.canon[4]); e != nil {
		t.Fatal(e)
	}
	// The provider is scoped to shard 0: other shards are not asked.
	p := svc.providers[0]
	if _, e := p.Height(ctx, 2, 1); !errors.Is(e, ErrUnavailable) {
		t.Fatal("scoped provider answered another shard")
	}
	cancel()
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if e := svc.Stop(context.Background()); e != nil {
		t.Fatal(e)
	}
}
