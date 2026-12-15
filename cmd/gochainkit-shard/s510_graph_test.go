package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/node/assembly"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/pluginkit/build"
)

// S5.10: under the BS2P root experiment the root's linked rollback names the
// block voter as its lock source (a rollback never deletes a lock target);
// other shards have no lock source.
func TestS510RootRollbackHasLocks(t *testing.T) {
	t.Setenv(passwordEnv, "test-password")
	out := filepath.Join(t.TempDir(), "net")
	if e := runInit(context.Background(), []string{"--out", out, "--shards", "3", "--validators", "4", "--accounts", "1", "--genesis-time", "1700000000", "--p2p-port", "29400", "--api-port", "28400", "--experiment", "s5x-bs2p-ph"}); e != nil {
		t.Fatal(e)
	}
	mf, e := shard.Load(filepath.Join(out, "platform.yaml"))
	if e != nil {
		t.Fatal(e)
	}
	for _, id := range []uint32{0, 1} {
		matches, _ := filepath.Glob(filepath.Join(out, "*", "*", "node.yaml"))
		var cfg string
		for _, m := range matches {
			raw, _ := os.ReadFile(m)
			if strings.Contains(string(raw), mf.Network(id)) {
				cfg = m
				break
			}
		}
		if cfg == "" {
			t.Fatalf("no node config for shard %d in %v", id, matches)
		}
		raw, _ := os.ReadFile(cfg)
		has := strings.Contains(string(raw), "locks: block-voter")
		if has != (id == 0) {
			t.Fatalf("shard %d rollback locks %v:\n%s", id, has, raw)
		}
		if id == 0 {
			// The experiment changes the root's chain identity, so only the
			// assembly and the lock source are checked here.
			f, e := os.Open(cfg)
			if e != nil {
				t.Fatal(e)
			}
			_, result, e := assembly.Load(context.Background(), f)
			f.Close()
			if e != nil {
				t.Fatal(e)
			}
			r, e := build.RequireByID[*neighbor.Rollback](result, "linked rollback", "rollback")
			if e != nil {
				t.Fatal(e)
			}
			if !r.HasLocks() {
				t.Fatal("root rollback assembled without a lock source")
			}
		}
	}
}
