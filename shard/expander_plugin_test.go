package shard

import (
	"context"
	"errors"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit/build"
)

// Only identity is needed here. Any calls into the hub during assembly fail.
type borrowedHub struct{ shardcap.NeighborHub }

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
	defer x.Close(ctx)
	graph := map[string]any{"borrowed": plugin("shard/attached-hub", map[string]any{"key": x.key}, nil)}
	hub, _, err := build.Build[shardcap.NeighborHub](ctx, graph, "borrowed")
	if err != nil || hub != deps.Hub {
		t.Fatal("nested graph did not borrow the process hub", err)
	}
	h, id, err := x.rootFinal(ctx)
	if err != nil || h != 9 || id != "confirmed" {
		t.Fatal(h, id, err)
	}
	if _, err = x.Observe(ctx, h, id); !errors.Is(err, unavailable) || !root.closed || x.adopted {
		t.Fatal("registry failure must release snapshot without adoption", err)
	}
}
