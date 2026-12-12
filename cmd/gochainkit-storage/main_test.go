package main

import (
	"bytes"
	"context"
	"errors"
	"github.com/lengzhao/pluginkit/build"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{nil, {"unknown"}, {"migrate"}, {"verify"}, {"migrate", "--db", "x", "extra"}} {
		var u usageError
		if err := run(context.Background(), args, &bytes.Buffer{}); !errors.As(err, &u) {
			t.Fatalf("%v: %v", args, err)
		}
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"help"}, &out); err != nil || !strings.Contains(out.String(), "migrate --db") {
		t.Fatal(err, out.String())
	}
}

// migrate must not touch anything when a previous backup or partial output
// exists, and must leave the source in place when conversion fails.
func TestMigrateRefusesLeftoversAndKeepsSource(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "chain.db")
	if err := os.WriteFile(db+".bak", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"migrate", "--db", db}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), ".bak") {
		t.Fatal("leftover backup ignored:", err)
	}
	os.Remove(db + ".bak")
	// A database that is not format 2 fails conversion; the source stays.
	if err := os.WriteFile(db, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"migrate", "--db", db}, &bytes.Buffer{}); err == nil {
		t.Fatal("non-ledger source migrated")
	}
	if _, err := os.Stat(db); err != nil {
		t.Fatal("source moved after failure:", err)
	}
	if _, err := os.Stat(db + ".bak"); err == nil {
		t.Fatal("backup created after failure")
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
