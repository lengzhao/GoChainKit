package shard

import (
	"context"
	"errors"
	"os"
	"testing"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit/build"
)

// Only identity is needed here. Any calls into the hub during assembly fail.
type borrowedHub struct {
	shardcap.NeighborHub
	chaincap.BranchGroup
	consensuscap.SealGuard
}

type testRoot struct {
	core.LedgerReader
	closed bool
}

func (*testRoot) Protocol() core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: "custom", Network: "test", Version: "1"}
}
func (*testRoot) Head(context.Context) (core.ID, error) { return "tip", nil }
func (r *testRoot) Snapshot(_ context.Context, id core.ID) (core.StateReader, error) {
	if id != "confirmed" {
		return nil, core.ErrNotFound
	}
	return &registrySnapshot{root: r}, nil
}

type registrySnapshot struct {
	core.StateReader
	root *testRoot
}

func (s *registrySnapshot) Close() error { s.root.closed = true; return nil }

type testRootProtocol struct {
	root *testRoot
}

func (p testRootProtocol) Protocol() core.ProtocolDescriptor { return p.root.Protocol() }
func (p testRootProtocol) NewConfirmationReader(chain core.ChainStore) (shardcap.ConfirmationReader, error) {
	if chain != p.root {
		return nil, errors.New("unexpected ledger")
	}
	return func(_ context.Context, head core.ID) (uint64, core.ID, error) {
		if head != "tip" {
			return 0, "", core.ErrNotFound
		}
		return 9, "confirmed", nil
	}, nil
}

func TestExpanderInjectedReaders(t *testing.T) {
	ctx := context.Background()
	root := new(testRoot)
	deps := ExpanderDeps{Topology: new(Topology), Root: root, Protocol: testRootProtocol{root: root}, Hub: new(borrowedHub)}
	if _, err := NewExpander(ExpanderConfig{}, deps); err == nil {
		t.Fatal("missing registry accepted")
	}
	unavailable := errors.New("registry unavailable")
	deps.Registry = func(context.Context, core.StateReader) ([]shardcap.Registration, error) { return nil, unavailable }
	x, err := NewExpander(ExpanderConfig{}, deps)
	if err != nil {
		t.Fatal(err)
	}
	h, id, err := x.rootFinal(ctx)
	if err != nil || h != 9 || id != "confirmed" {
		t.Fatal(h, id, err)
	}
	if _, err = x.Observe(ctx, h, id); !errors.Is(err, unavailable) || !root.closed || x.adopted {
		t.Fatal("registry failure must release snapshot without adoption", err)
	}
}

func TestTopologySubscriptionsAndWriters(t *testing.T) {
	b, err := sample(2, 4).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	cfg := TopologyConfig{Manifest: string(b), File: t.TempDir() + "/topology"}
	topo, err := NewTopology(cfg, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		stop, err := topo.Subscribe(func(context.Context, *shardcap.NeighborUpdate) (func(bool), error) { return nil, nil })
		if err != nil {
			t.Fatal(err)
		}
		stop()
		stop()
	}
	if len(topo.watchers) != 0 {
		t.Fatal("retained subscribers")
	}
	done := make(chan error, 32)
	for i := range 32 {
		go func() { _, err := topo.Advance(t.Context(), nil, uint64(i+1)); done <- err }()
	}
	x := &Expander{d: ExpanderDeps{Topology: topo}, children: newSupervisor(Expand{}, nil)}
	for range 32 {
		if v := x.View(); v.Horizon != horizon(v.RootFinal, topo.publicity) {
			t.Fatal("mixed checkpoint", v)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	recovered, err := NewTopology(cfg, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	cp := recovered.Checkpoint()
	if cp.RootFinal != 32 || cp.Version == 0 || cp.Version != topo.Checkpoint().Version {
		t.Fatal("checkpoint mismatch", cp)
	}
	if recovered.Horizon() != topo.Horizon() || topo.Horizon() != horizon(32, topo.publicity) {
		t.Fatal("lost update")
	}
}

func TestNestedParents(t *testing.T) {
	graph := map[string]any{"hub": plugin("shard/attached-hub", nil, nil), "topo": plugin("shard/attached-topology", nil, nil)}
	if rt, err := build.Open[shardcap.NeighborHub](t.Context(), graph, "hub"); err == nil {
		rt.Close()
		t.Fatal("accepted missing parent")
	}
	for range 2 {
		parent := NestedDeps{Hub: new(borrowedHub), Topology: new(Topology)}
		t.Run("platform", func(t *testing.T) {
			t.Parallel()
			ctx := parent.context(t.Context())
			err := build.WithRoot[shardcap.NeighborHub](ctx, graph, "hub", func(_ context.Context, h shardcap.NeighborHub) error {
				if h.(*parentHub).NeighborHub != parent.Hub {
					t.Error("wrong hub")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			err = build.WithRoot[shardcap.Topology](ctx, graph, "topo", func(_ context.Context, v shardcap.Topology) error {
				if v.(*parentTopology).Topology != parent.Topology {
					t.Error("wrong topology")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTopologyRejectsUnversionedCheckpointAndRestoresView(t *testing.T) {
	mf := sample(2, 4)
	b, err := mf.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	cfg := TopologyConfig{Manifest: string(b), File: t.TempDir() + "/topology"}
	legacy := struct {
		Platform      string                  `json:"platform"`
		Horizon       uint64                  `json:"horizon"`
		Registrations []shardcap.Registration `json:"registrations"`
	}{Platform: PlatformHex(mf), Horizon: 123}
	raw, err := wirecodec.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg.File, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = NewTopology(cfg, struct{}{}); err == nil {
		t.Fatal("unversioned topology accepted")
	}
	cfg.File = t.TempDir() + "/current"
	topo, err := NewTopology(cfg, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = topo.Advance(t.Context(), nil, 123); err != nil {
		t.Fatal(err)
	}
	topo, err = NewTopology(cfg, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	x := &Expander{d: ExpanderDeps{Topology: topo}, children: newSupervisor(Expand{}, nil)}
	x.children.ensure(t.Context(), 2, 0)
	view := x.View()
	if view.Version != 1 || view.RootFinal != 123 || view.Horizon != horizon(123, topo.publicity) || !view.Shards[0].ActiveAtFinal || view.Shards[1].Runtime != "retrying" || view.Shards[1].RetryAt == nil || view.Shards[1].API != "" {
		t.Fatal(view)
	}
	if _, err := topo.Advance(t.Context(), nil, 124); err != nil {
		t.Fatal(err)
	}
	if v := x.View(); v.Version != 2 || v.RootFinal != 124 || v.Horizon != horizon(124, topo.publicity) {
		t.Fatal(v)
	}
}

func TestManagedNeighborSubscriptions(t *testing.T) {
	mf := sample(2, 4)
	b, err := mf.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	topo, err := NewTopology(TopologyConfig{Manifest: string(b), File: dir + "/topology"}, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	graph, err := NestedGraph(mf, 2, dir, Endpoint{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := NestedDeps{Hub: new(borrowedHub), Topology: topo}.context(t.Context())
	type starter interface{ Start(context.Context) error }
	for range 100 {
		err := build.WithRoot[starter](ctx, graph, "neighbors", func(ctx context.Context, svc starter) error {
			if len(topo.watchers) != 2 {
				t.Errorf("expected verifier and sync, got %d", len(topo.watchers))
			}
			return svc.Start(ctx)
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(topo.watchers) != 0 {
			t.Fatal("child leaked subscriptions")
		}
	}
}

type checkpointTopology struct {
	ExpansionTopology
	cp Checkpoint
}

func (t checkpointTopology) Checkpoint() Checkpoint { return t.cp }

type startupHub struct {
	shardcap.NeighborHub
	expected []uint64
	failed   chan error
}

func (h *startupHub) ExpectShards(ids []uint64) func(error) {
	h.expected = ids
	return func(err error) { h.failed <- err }
}

func TestExpanderRestoresBeforeRoot(t *testing.T) {
	cp := Checkpoint{Manifest: sample(3, 4), Registrations: []shardcap.Registration{{ID: 2}, {ID: 3}, {ID: 4}}}
	h := &startupHub{failed: make(chan error, 1)}
	failure := errors.New("child open failed")
	children := newSupervisor(Expand{P2P: "/ip4/127.0.0.1/tcp/8000", API: "127.0.0.1:9000"}, func(ctx context.Context, id uint64, ep Endpoint, ready func(bool)) error {
		if len(h.expected) != 1 || h.expected[0] != 3 || id != 3 || ep.API != "127.0.0.1:9001" {
			return errors.New("wrong checkpoint or ordinal")
		}
		return failure
	})
	x := &Expander{d: ExpanderDeps{Topology: checkpointTopology{cp: cp}, Hub: h}, static: map[uint64]bool{1: true, 2: true}, children: children}
	if err := x.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer x.Stop(t.Context())
	if err := children.wait(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-h.failed:
		if !errors.Is(err, failure) {
			t.Fatal(err)
		}
	default:
		t.Fatal("root ledger was not notified about failed child")
	}
}
