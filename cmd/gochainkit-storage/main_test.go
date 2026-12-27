package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/node/assembly"
	"github.com/lengzhao/GoChainKit/storage/admin"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
)

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{nil, {"unknown"}, {"verify"}, {"verify", "--config", "x", "extra"}} {
		var u usageError
		if err := run(context.Background(), args, &bytes.Buffer{}); !errors.As(err, &u) {
			t.Fatalf("%v: %v", args, err)
		}
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"help"}, &out); err != nil || !strings.Contains(out.String(), "verify --config") {
		t.Fatal(err, out.String())
	}
}

func TestPruneRequiresExplicitRetention(t *testing.T) {
	var out bytes.Buffer
	err := run(context.Background(), []string{"prune", "--config", "missing"}, &out)
	if err == nil || !strings.Contains(err.Error(), "--retain") {
		t.Fatalf("missing retention accepted: %v", err)
	}
	err = run(context.Background(), []string{"prune", "--config", "missing", "--retain", "2"}, &out)
	if err == nil || errors.As(err, new(usageError)) {
		t.Fatalf("prune invocation rejected by parser: %v", err)
	}
}

type lifecycleProbe struct {
	events *[]string
	name   string
}

func (p *lifecycleProbe) Start(context.Context) error {
	*p.events = append(*p.events, "start:"+p.name)
	return nil
}
func (p *lifecycleProbe) Stop(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	*p.events = append(*p.events, "stop:"+p.name)
	return nil
}
func TestMaintenanceStartsDependenciesAndStopsAfterCancel(t *testing.T) {
	var events []string
	dep := &lifecycleProbe{events: &events, name: "archive"}
	ledger := &lifecycleProbe{events: &events, name: "ledger"}
	ctx, cancel := context.WithCancel(context.Background())
	result := &build.Result{Instances: []build.Instance{{ID: "archive", Value: dep}, {ID: "ledger", Value: ledger}}}
	err := runMaintenance(ctx, result, func() error { cancel(); return nil })
	if err != nil || strings.Join(events, ",") != "start:archive,start:ledger,stop:ledger,stop:archive" {
		t.Fatalf("events %v, err %v", events, err)
	}
}

func TestSnapshotCommandFailuresPreserveDestination(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"backup", "--socket", filepath.Join(dir, "missing.sock"), "--out", path},
		{"import", "--config", "missing.yaml", "--in", "missing.snap", "--db", path},
	} {
		err := run(context.Background(), args, &bytes.Buffer{})
		var usage usageError
		if err == nil || errors.As(err, &usage) {
			t.Fatalf("command not implemented or no failure: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "original" {
			t.Fatalf("changed destination: %q %v", data, err)
		}
	}
}

type snapshotLedger interface {
	auditable
	admin.Exporter
}

func TestLiveBackupImportRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir, err := os.MkdirTemp("/tmp", "gck-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "node.yaml")
	writeConfig := func(db string) {
		t.Helper()
		data := fmt.Sprintf("protocol:\n  use: protocol/kv\n  config: {chainID: dev, stateCommitment: state-tree/v1}\nbackend:\n  use: storage/backend/bolt\n  config: {path: %q}\nledger:\n  use: storage/kv\n  deps: {protocol: protocol, backend: backend}\n", db)
		if err := os.WriteFile(config, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(filepath.Join(dir, "source.db"))
	f, err := os.Open(config)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := assembly.Decode(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	ledger, _, err := build.Build[snapshotLedger](ctx, cfg.Plugins, "ledger")
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer ledger.Stop(context.Background())
	socket := filepath.Join(dir, "admin.sock")
	server, err := admin.New(admin.Config{Socket: socket}, admin.Deps{Ledger: ledger})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()
	defer func() {
		cancel()
		stop, c := context.WithTimeout(context.Background(), time.Second)
		defer c()
		server.Stop(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	snap := filepath.Join(dir, "backup.snap")
	dest := filepath.Join(dir, "restored.db")
	if err := run(ctx, []string{"backup", "--socket", socket, "--out", snap}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	// Source is still open: restore must construct dependencies without opening it.
	if err := run(ctx, []string{"import", "--config", config, "--in", snap, "--db", dest}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	writeConfig(dest)
	var verified bytes.Buffer
	if err := run(ctx, []string{"verify", "--config", config}, &verified); err != nil {
		t.Fatal(err)
	}
	// verify reports the restored head so operators can compare it with the
	// source before switching; a linear ledger has no height index.
	head, err := ledger.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := "\nhead " + hex.EncodeToString([]byte(head)) + "\n"; !strings.HasSuffix(verified.String(), want) {
		t.Fatalf("verify output %q, want suffix %q", verified.String(), want)
	}
	restored, _, err := build.Build[snapshotLedger](ctx, func() map[string]any {
		f, _ := os.Open(config)
		defer f.Close()
		c, e := assembly.Decode(f)
		if e != nil {
			t.Fatal(e)
		}
		return c.Plugins
	}(), "ledger")
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer restored.Stop(context.Background())
	var again bytes.Buffer
	if err := restored.ExportSnapshot(ctx, &again); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(snap)
	if err != nil || !bytes.Equal(original, again.Bytes()) {
		t.Fatal("snapshot round trip changed ledger", err)
	}
}

// Shard members with contracts (shard 12/16 wallet demo) build their ledger
// over contract/vm and the neighbor service; verify could not open them.
func TestVerifyBuildsContractShardLedgers(t *testing.T) {
	for _, kind := range []string{"contract/vm", "replication/neighbor", "storage/kv", "storage/backend/bolt"} {
		if _, ok := pluginkit.Describe(kind); !ok {
			t.Errorf("plugin %q not linked into gochainkit-storage", kind)
		}
	}
}

type managedProbe struct {
	events  *[]string
	failure error
}

func (p *managedProbe) Prepare(context.Context) error {
	*p.events = append(*p.events, "prepare")
	return p.failure
}
func (p *managedProbe) Close(ctx context.Context) error {
	*p.events = append(*p.events, "close")
	return ctx.Err()
}

type dualProbe struct{ *lifecycleProbe }

func (p *dualProbe) Close(ctx context.Context) error { return p.Stop(ctx) }

func TestMaintenanceMixedRollback(t *testing.T) {
	var events []string
	fail := errors.New("partial setup")
	graph := &build.Result{Instances: []build.Instance{
		{ID: "store", Value: &dualProbe{&lifecycleProbe{events: &events, name: "store"}}},
		{ID: "service", Value: &managedProbe{events: &events, failure: fail}},
		{ID: "unused", Value: &lifecycleProbe{events: &events, name: "unused"}},
	}}
	err := runMaintenance(t.Context(), graph, func() error { t.Fatal("work after failed prepare"); return nil })
	if !errors.Is(err, fail) || strings.Join(events, ",") != "start:store,prepare,close,stop:store" {
		t.Fatalf("%v: %v", events, err)
	}
}
