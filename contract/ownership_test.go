package contract_test

import (
	"context"
	"testing"

	_ "github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
	"github.com/lengzhao/vm/assembly"
	"github.com/lengzhao/vm/cap/artifact"
	"github.com/lengzhao/vm/cap/runner"
)

type ownedRunner struct{ stops int }

func (*ownedRunner) Run(context.Context, *artifact.Artifact, runner.CallRequest) (*runner.CallResult, error) {
	panic("unused")
}
func (r *ownedRunner) Close(context.Context) error { r.stops++; return nil }

func init() {
	pluginkit.Register("test/owned-runner", func() (*ownedRunner, error) { return &ownedRunner{}, nil })
}

func TestRunnerHasOneOwner(t *testing.T) {
	cfg := assembly.Config{Root: "outer", Plugins: map[string]any{
		"base":  map[string]any{"use": "test/owned-runner"},
		"inner": map[string]any{"use": "contract/vm/runner", "deps": map[string]any{"inner": "base"}},
		"outer": map[string]any{"use": "contract/vm/runner", "deps": map[string]any{"inner": "inner"}},
	}}
	_, rt, err := assembly.BuildAs[runner.Runner](t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	base, ok := build.GetByID[*ownedRunner](rt.Result, "base")
	if !ok {
		t.Fatal("missing runner")
	}
	for range 2 {
		if err := rt.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if base.stops != 1 {
		t.Fatalf("base stopped %d times", base.stops)
	}
}
