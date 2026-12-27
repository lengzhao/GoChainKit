package shard_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	q "github.com/lengzhao/GoChainKit/contract/buildqueue"
	"github.com/lengzhao/GoChainKit/core"
	model "github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/shard/account"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/app/configio"
	"github.com/lengzhao/pluginkit/build"
)

type offlineCompiler struct{}

func (offlineCompiler) Build(context.Context, q.Profile, string) ([]byte, error) {
	return nil, errors.New("unexpected compilation during genesis")
}

func init() {
	pluginkit.Register("test/offline-compiler", func() (q.Builder, error) { return offlineCompiler{}, nil })
	pluginkit.Register("shard/profile/test-source", func() (*shard.Profile, error) {
		p := account.Assembly{SourceBuilder: func(g shard.GraphScope, plugins map[string]any, compiler, runtime string) string {
			plugins["local-compiler"] = g.Plugin("test/offline-compiler", nil, nil)
			return "local-compiler"
		}}.NewProfile()
		base := p.ConfigureChain
		p.ConfigureChain = func(g shard.GraphScope, plugins map[string]any, parts *shard.NodeParts, m *shard.Manifest, s *shard.Shard, member, dir string) error {
			if err := base(g, plugins, parts, m, s, member, dir); err != nil {
				return err
			}
			// A profile is free to name its capability provider independently.
			plugins["custom-reporter"] = plugins["sourcequeue"]
			delete(plugins, "sourcequeue")
			plugins["model"].(map[string]any)["deps"].(map[string]string)["resolver"] = g.Name("custom-reporter")
			parts.CapabilitySources = []string{"custom-reporter"}
			return nil
		}
		return p, nil
	})
}

func sourceManifest(t *testing.T, profile string) *shard.Manifest {
	t.Helper()
	m := shard.Manifest{Version: shard.Version, Name: "external", Profile: profile, GenesisTime: 1700000000, Management: shard.Management{PublicitySlots: 24}, Shards: []shard.Shard{{ID: 1, Members: []shard.Member{{ID: "alice", Key: shard.Key{Algorithm: shard.KeyAlgorithm, Bytes: bytes.Repeat([]byte{1}, 32)}}}}}}
	m.Contracts.Runtime = shard.ContractRuntime
	m.Contracts.SourceWindow = 30
	if err := m.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	return &m
}

func TestExternalSourceProfile(t *testing.T) {
	t.Setenv("GCK_WORKER", "")
	m := sourceManifest(t, "test-source")
	for _, mode := range []string{shard.VerifyFull, shard.VerifyLocal} {
		graph, err := shard.Graph(m, 1, "alice", shard.Node{Directory: t.TempDir(), Verify: mode})
		if err != nil {
			t.Fatal(err)
		}
		pre := ""
		if mode == shard.VerifyFull {
			pre = shard.ShardPrefix(1)
		}
		snapshot := graph["capability-snapshot"].(map[string]any)
		names := snapshot["config"].(map[string]any)["names"].([]string)
		refs := snapshot["deps"].(map[string]any)["sources"].([]string)
		if !slices.Equal(names, refs) || !slices.Contains(names, pre+"custom-reporter") || slices.Contains(names, pre+"sourcequeue") {
			t.Fatalf("%s: %v", mode, names)
		}
		deps := graph[pre+"source-builds"].(map[string]any)["deps"].(map[string]string)
		if deps["builder"] != pre+"local-compiler" {
			t.Fatal(deps)
		}
		resources := graph[pre+"node"].(map[string]any)["deps"].(map[string]any)["resources"].([]string)
		if i := slices.Index(resources, pre+"source-builds"); i < 0 || i >= slices.Index(resources, pre+"ledger") {
			t.Fatal(resources)
		}
	}
}

// Exercise the actual generated graph, including the local Docker profile and
// queue lifecycle. No node keys, network listeners or transaction submission.
func TestSourceWorkerGraph(t *testing.T) {
	if os.Getenv("GCK_WORKER") == "" {
		t.Skip("set GCK_WORKER to a local worker image ID")
	}
	m := sourceManifest(t, shard.DefaultProfile)
	data, err := shard.GraphYAML(m, 1, "alice", shard.Node{Directory: t.TempDir(), Verify: shard.VerifyFull})
	if err != nil {
		t.Fatal(err)
	}
	graph, err := configio.Decode(configio.Document{Data: data})
	if err != nil {
		t.Fatal(err)
	}
	pre := shard.ShardPrefix(1)
	resolver, result, err := build.Build[model.SourceResolver](t.Context(), graph, pre+"sourcequeue")
	if err != nil {
		t.Fatal(err)
	}
	queue, ok := build.GetByID[core.Lifecycle](result, pre+"source-builds")
	if !ok {
		t.Fatal("queue not available")
	}
	if err := queue.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := queue.Stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	rec := model.SourceRecord{Publication: model.Publication{Version: 1, Source: []byte("package contract\n//vm:view\nfunc Read() uint64 { return 1 }"), Compiler: sha256.Sum256([]byte("gck/source/compiler/v1")), Runtime: sha256.Sum256([]byte("gck/source/runtime/v1"))}}
	got, err := resolver.Resolve(t.Context(), "chain", 1, rec)
	if err != nil || got.Status != model.Active || len(got.ABI) == 0 {
		t.Fatalf("status %v: %v", got.Status, err)
	}
	rec.Result = got
	loader := resolver.(interface {
		Package(context.Context, core.ID, uint64, model.SourceRecord) ([]byte, error)
	})
	if pkg, err := loader.Package(t.Context(), "chain", 1, rec); err != nil || len(pkg) == 0 {
		t.Fatalf("load: %v", err)
	}
	rec.Result.ManifestHash[0] ^= 1
	if _, err := loader.Package(t.Context(), "chain", 1, rec); !errors.Is(err, q.ErrMismatch) {
		t.Fatalf("wrong proof: %v", err)
	}
}
