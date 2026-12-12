package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/node/assembly"
	"github.com/lengzhao/pluginkit/build"
)

// Use the binary's real import list, so a missing registration cannot be masked
// by imports in an integration test. Every preset gets fresh instances twice.
func TestAllPresetsRunAndReopen(t *testing.T) {
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "preset-test-password")
	paths, err := filepath.Glob("../../presets/*.yaml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("presets: %v", err)
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg := strings.ReplaceAll(string(raw), "data/", filepath.ToSlash(t.TempDir())+"/")
			cfg = regexp.MustCompile(`127\.0\.0\.1:[0-9]+`).ReplaceAllString(cfg, "127.0.0.1:0")
			cfg = regexp.MustCompile(`tcp/[0-9]+`).ReplaceAllString(cfg, "tcp/0")
			cfg = strings.ReplaceAll(cfg, "interval: 1s", "interval: 20ms")
			var previous core.ID
			for phase := 0; phase < 2; phase++ {
				root, result, err := assembly.Load(context.Background(), strings.NewReader(cfg))
				if err != nil {
					t.Fatal(err)
				}
				ledger, _ := build.RequireByID[core.LedgerReader](result, "ledger", "ledger")
				var expected core.ID
				if ledger != nil {
					protocol, err := build.RequireByID[core.Protocol](result, "protocol", "protocol")
					if err != nil {
						t.Fatal(err)
					}
					genesis, _, err := protocol.Genesis(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					expected = genesis.ID()
					if phase > 0 {
						expected = previous
					}
					// Reopen before consensus advances and recover a block observed in the
					// previous run. Shutdown may have committed additional blocks.
					if phase > 0 {
						lifecycle, err := build.RequireByID[core.Lifecycle](result, "ledger", "ledger")
						if err != nil {
							t.Fatal(err)
						}
						if err := lifecycle.Start(context.Background()); err != nil {
							t.Fatal(err)
						}
						head, err := ledger.Head(context.Background())
						if err != nil || head == "" || head == genesis.ID() {
							t.Fatalf("reopened head %x: %v", head, err)
						}
						block, err := ledger.Block(context.Background(), previous)
						if err != nil || block.ID() != previous {
							t.Fatalf("persisted block %x missing: %v", previous, err)
						}
						expected = head
						if err := lifecycle.Stop(context.Background()); err != nil {
							t.Fatal(err)
						}
						// Stopped instances are not restartable; build a fresh graph for Run.
						root, result, err = assembly.Load(context.Background(), strings.NewReader(cfg))
						if err != nil {
							t.Fatal(err)
						}
						ledger, err = build.RequireByID[core.LedgerReader](result, "ledger", "ledger")
						if err != nil {
							t.Fatal(err)
						}
					}
				}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- root.Run(ctx) }()
				stopped := false
				stop := func() {
					if !stopped {
						stopped = true
						cancel()
						select {
						case err := <-done:
							if err != nil {
								t.Error(err)
							}
						case <-time.After(10 * time.Second):
							t.Error("shutdown timeout")
						}
					}
				}
				t.Cleanup(stop)
				deadline := time.Now().Add(15 * time.Second)
				ready := false
				for time.Now().Before(deadline) {
					select {
					case err := <-done:
						stopped = true
						cancel()
						t.Fatalf("stopped early: %v", err)
					default:
					}
					if ledger != nil {
						head, err := ledger.Head(context.Background())
						if err == nil && head != expected {
							previous = head
							ready = true
							break
						}
					} else {
						service, err := build.RequireByID[interface{ Addresses() []string }](result, "tools", "tools")
						if err != nil {
							t.Fatal(err)
						}
						if len(service.Addresses()) > 0 {
							ready = true
							break
						}
					}
					time.Sleep(5 * time.Millisecond)
				}
				if !ready {
					t.Fatal("preset did not become ready or advance")
				}
				stop()
			}
		})
	}
}
