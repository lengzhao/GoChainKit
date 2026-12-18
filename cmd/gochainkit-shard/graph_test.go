package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/shard"
)

func uses(p map[string]any) map[string]string {
	out := map[string]string{}
	for k, v := range p {
		out[k] = v.(map[string]any)["use"].(string)
	}
	return out
}

// TestGraphVerificationModes: a one-shard (plain) graph assembles no
// cross-shard module; a full node executes every shard but signs only its
// own; a local node runs its shard and checks neighbors with trusted nodes.
func TestGraphVerificationModes(t *testing.T) {
	t.Setenv(passwordEnv, "test-password")
	ctx := context.Background()
	single := filepath.Join(t.TempDir(), "single")
	if e := runInit(ctx, []string{"--out", single, "--shards", "1", "--validators", "1", "--accounts", "0", "--genesis-time", "1700000000"}); e != nil {
		t.Fatal(e)
	}
	mf1, e := shard.Load(filepath.Join(single, "platform.yaml"))
	if e != nil {
		t.Fatal(e)
	}
	g, e := shard.Graph(mf1, 1, "s1-v00", shard.Node{Directory: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	// A root-only platform verifies fully too: it follows the adopted
	// topology and starts the children the root registers (no group yet).
	got := uses(g)
	for k, want := range map[string]string{"topology": "shard/topology", "expander": "shard/expander", "s1-neighbors": "replication/neighbor", "s1-neighbor-verifier": "protocol/composed/poa/neighbor-verifier"} {
		if got[k] != want {
			t.Fatalf("single-shard graph: %s is %q, want %q", k, got[k], want)
		}
	}
	for k, use := range got {
		if use == "node/group" {
			t.Fatalf("single-shard graph assembles %s (%s)", k, use)
		}
	}

	out := filepath.Join(t.TempDir(), "net")
	if e := runInit(ctx, []string{"--out", out, "--shards", "3", "--validators", "3", "--local", "1", "--accounts", "0", "--genesis-time", "1700000000", "--p2p-port", "29100", "--api-port", "28100", "--follow-p2p-port", "39100", "--follow-api-port", "38100"}); e != nil {
		t.Fatal(e)
	}
	raw, _ := os.ReadFile(filepath.Join(out, "network.json"))
	var layout Layout
	if e := json.Unmarshal(raw, &layout); e != nil {
		t.Fatal(e)
	}
	mf, e := shard.Load(layout.Manifest)
	if e != nil {
		t.Fatal(e)
	}
	n := layout.Shards[0].Nodes[0]
	if n.Verify != shard.VerifyFull || len(n.Follow) != 2 || layout.Shards[0].Nodes[2].Verify != shard.VerifyLocal {
		t.Fatalf("layout modes %+v", layout.Shards[0].Nodes)
	}
	follow := map[uint64]shard.Endpoint{}
	for _, f := range n.Follow {
		follow[f.Shard] = shard.Endpoint{P2P: f.P2P, API: strings.TrimPrefix(f.API, "http://")}
	}
	full, e := shard.Graph(mf, 1, n.Member, shard.Node{Directory: t.TempDir(), Follow: follow})
	if e != nil {
		t.Fatal(e)
	}
	u := uses(full)
	signing := map[string]bool{}
	for k, use := range u {
		if use == "protocol/composed/poa/sealer" || use == "protocol/composed/poa/voter" || use == "keystore/signer" {
			signing[k] = true
		}
	}
	if len(signing) != 3 || !signing["s1-producer"] || !signing["s1-voter"] || !signing["signer"] {
		t.Fatalf("signing plugins %v", signing)
	}
	for j := 1; j <= 3; j++ {
		pre := shard.ShardPrefix(uint64(j))
		for _, k := range []string{"ledger", "executor", "importer", "replication", "network", "api", "neighbors", "node"} {
			if _, ok := u[pre+k]; !ok {
				t.Fatalf("full graph lacks %s%s", pre, k)
			}
		}
		cons := full[pre+"consensus"].(map[string]any)["deps"].(map[string]string)
		if _, ok := cons["producer"]; ok != (j == 1) {
			t.Fatalf("shard %d consensus producer = %v", j, ok)
		}
		nb := full[pre+"neighbors"].(map[string]any)
		if nb["deps"].(map[string]any)["hub"] != "neighbor-hub" || len(nb["config"].(map[string]any)["endpoints"].(map[string][]string)) != 0 {
			t.Fatalf("shard %d neighbors not read in-process: %+v", j, nb)
		}
	}
	if u["node"] != "node/group" {
		t.Fatal("full graph does not run the shards side by side")
	}
	if _, e := shard.Graph(mf, 1, n.Member, shard.Node{Directory: t.TempDir()}); e == nil {
		t.Fatal("full graph without follow endpoints")
	}

	loc := layout.Shards[0].Nodes[2]
	cfg, e := os.ReadFile(loc.Config)
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{"trusted:", n.Follow[0].API, n.Follow[1].API, "use: replication/neighbor\n"} {
		if !strings.Contains(string(cfg), want) {
			t.Fatalf("local config lacks %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(string(cfg), "http://http://") || strings.Contains(string(cfg), "s2-ledger") || strings.Contains(string(cfg), "poa/sealer") && strings.Count(string(cfg), "poa/sealer") != 1 {
		t.Fatal("local config executes other shards")
	}
	assemble(t, loc.Config, mf, 1)
	assemble(t, layout.Shards[1].Nodes[1].Config, mf, 2)
}
