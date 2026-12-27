package contract_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
	"github.com/lengzhao/vm/cap/artifact"
	vmcontract "github.com/lengzhao/vm/cap/contract"
)

type countingReader struct {
	inner vmcontract.ContractReader
	calls atomic.Int32
}

func (r *countingReader) Get(ctx context.Context, address string) (*vmcontract.Contract, error) {
	r.calls.Add(1)
	return r.inner.Get(ctx, address)
}

type countingMaterializer struct {
	inner contract.ArtifactMaterializer
	calls atomic.Int32
}

func (m *countingMaterializer) Materialize(ctx context.Context, pkg []byte) (*artifact.Artifact, error) {
	m.calls.Add(1)
	return m.inner.Materialize(ctx, pkg)
}

func init() {
	pluginkit.Register("test/reader", func(_ struct{}, d struct {
		Inner vmcontract.ContractReader `json:"inner"`
	}) (*countingReader, error) {
		return &countingReader{inner: d.Inner}, nil
	})
	pluginkit.Register("test/materializer", func(_ struct{}, d struct {
		Inner contract.ArtifactMaterializer `json:"inner"`
	}) (*countingMaterializer, error) {
		return &countingMaterializer{inner: d.Inner}, nil
	})
}

func TestExternalCodeComposition(t *testing.T) {
	ctx := t.Context()
	graph := map[string]any{
		"disk":    map[string]any{"use": "contract/vm/materializer", "config": map[string]any{"directory": t.TempDir()}},
		"local":   map[string]any{"use": "test/materializer", "deps": map[string]any{"inner": "disk"}},
		"journal": map[string]any{"use": "contract/vm/code", "deps": map[string]any{"materializer": "local"}},
		"one":     map[string]any{"use": "test/reader", "deps": map[string]any{"inner": "journal"}},
		"two":     map[string]any{"use": "test/reader", "deps": map[string]any{"inner": "one"}},
		"runtime": map[string]any{"use": "contract/vm", "deps": map[string]any{"reader": "two", "materializer": "local"}},
	}
	rt, result, err := build.Build[*contract.Runtime](ctx, graph, "runtime")
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop(context.Background())
	h := newHost(t, map[string][]byte{}, 7)
	pkg := counterPackage(t)
	if _, err := rt.Inspect(ctx, pkg); err != nil {
		t.Fatal(err)
	}
	address, err := rt.Deploy(ctx, h.j, pkg)
	if err != nil {
		t.Fatal(err)
	}
	if got := decode[int64](t, call(t, rt, h, address, 1_000_000, "Add", int64(10), int64(32))); got != 42 {
		t.Fatal(got)
	}
	m, ok := build.GetByID[*countingMaterializer](result, "local")
	if !ok || m.calls.Load() != 3 {
		t.Fatal("inspect, deploy and cold load must share materializer")
	}
	peer, err := rt.Deploy(ctx, h.j, peerPackage(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := decode[int64](t, call(t, rt, h, address, 2_000_000, "Relay", string(peer), int64(4))); got != 4 {
		t.Fatal(got)
	}
	for _, id := range []string{"one", "two"} {
		r, ok := build.GetByID[*countingReader](result, id)
		if !ok || r.calls.Load() < 3 {
			t.Fatalf("reader %s bypassed", id)
		}
	}
	graph["runtime"].(map[string]any)["deps"] = map[string]any{"reader": "disk", "materializer": "local"}
	if _, _, err := build.Build[*contract.Runtime](ctx, graph, "runtime"); err == nil {
		t.Fatal("accepted materializer as reader")
	}
}

type unavailable struct{ err error }

func (u unavailable) Materialize(context.Context, []byte) (*artifact.Artifact, error) {
	return nil, u.err
}

func TestExternalMaterializerFailure(t *testing.T) {
	fault := errors.New("local cache unavailable")
	rt, err := contract.OpenWithDeps(t.Context(), contract.Config{}, contract.Deps{Materializer: unavailable{fault}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop(context.Background())
	if _, err = rt.Inspect(t.Context(), nil); !errors.Is(err, fault) || errors.Is(err, contract.ErrRejected) {
		t.Fatal(err)
	}
}
