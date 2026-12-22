package platform

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	shardkeys "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/keys"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/workspace"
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
	t.Setenv(shardkeys.PasswordEnv, "test-password")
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
	resources := g["s1-node"].(map[string]any)["deps"].(map[string]any)["resources"].([]string)
	if len(resources) < 2 || resources[0] != "expander" || resources[1] != "s1-ledger" {
		t.Fatalf("checkpoint restore must precede ledger startup: %v", resources)
	}
	got := uses(g)
	if got["shard-registry"] != "model/account/shard-registry" || g["expander"].(map[string]any)["deps"].(map[string]string)["registry"] != "shard-registry" {
		t.Fatal("expander missing registry plugin")
	}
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
	var layout workspace.Layout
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
	if len(signing) != 2 || !signing["s1-producer"] || signing["s1-voter"] || !signing["signer"] {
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

// TestConfigCandidateOutsideManifest: on an election platform a fresh key
// whose member ID no manifest lists gets a full-verification node that
// assembles a signer and sealer for its own shard only (they sign
// once the chain elects the key); a listed ID still needs its manifest key,
// and static PoA (sharded or a plain chain) refuses unknown IDs.
func TestConfigCandidateOutsideManifest(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	ctx := context.Background()
	initNet := func(extra ...string) (string, *shard.Manifest) {
		t.Helper()
		out := filepath.Join(t.TempDir(), "net")
		args := append([]string{"--out", out, "--validators", "2", "--accounts", "0", "--genesis-time", "1700000000", "--slot-seconds", "2", "--delay-seconds", "4", "--p2p-port", "29300", "--api-port", "28300", "--follow-p2p-port", "39300", "--follow-api-port", "38300"}, extra...)
		if e := runInit(ctx, args); e != nil {
			t.Fatal(e)
		}
		mf, e := shard.Load(filepath.Join(out, "platform.yaml"))
		if e != nil {
			t.Fatal(e)
		}
		return out, mf
	}
	fresh := filepath.Join(t.TempDir(), "newcomer")
	if e := runKeygen(ctx, []string{"--dir", fresh}); e != nil {
		t.Fatal(e)
	}
	follow := []string{"--follow", "2=/ip4/127.0.0.1/tcp/39390,127.0.0.1:38390", "--follow-seed", "2=/ip4/127.0.0.1/tcp/29400/p2p/12D3KooWDpJ7As7BWAwRMfu1VU2WCqNjvq387JEYKDBj4kx6nXTN"}
	config := func(out string, member, dir, cfg string, shardArgs ...string) error {
		args := append([]string{"--manifest", filepath.Join(out, "platform.yaml"), "--shard", "1", "--member", member, "--dir", dir, "--out", cfg, "--p2p", "/ip4/127.0.0.1/tcp/29399", "--api", "127.0.0.1:28399", "--seed", "/ip4/127.0.0.1/tcp/29300/p2p/12D3KooWDpJ7As7BWAwRMfu1VU2WCqNjvq387JEYKDBj4kx6nXTN"}, shardArgs...)
		return runConfig(ctx, args)
	}

	out, mf := initNet("--shards", "2", "--election", "60:2:10coin:10coin:1coin")
	cfg := filepath.Join(t.TempDir(), "node.yaml")
	if e := config(out, "newcomer", fresh, cfg, follow...); e != nil {
		t.Fatal(e)
	}
	g, e := shard.Graph(mf, 1, "newcomer", shard.Node{Directory: fresh, Follow: map[uint64]shard.Endpoint{2: {P2P: "/ip4/127.0.0.1/tcp/39390", API: "127.0.0.1:38390"}}})
	if e != nil {
		t.Fatal(e)
	}
	u := uses(g)
	if u["s1-producer"] != "protocol/composed/poa/sealer" || u["s1-voter"] != "" || u["signer"] != "keystore/signer" || u["s1-members"] != "protocol/composed/poa/governed-members" {
		t.Fatalf("candidate graph signing plugins: %v", u)
	}
	if _, ok := u["s2-producer"]; ok {
		t.Fatal("candidate signs a shard it did not register on")
	}
	if p := g["s1-protocol"].(map[string]any)["config"].(map[string]any)["producer"]; p != hex.EncodeToString([]byte("newcomer")) {
		t.Fatalf("producer header %v", p)
	}
	assemble(t, cfg, mf, 1)
	// A listed member ID keeps its manifest key.
	if e := config(out, "s1-v00", fresh, filepath.Join(t.TempDir(), "x.yaml"), follow...); e == nil || !strings.Contains(e.Error(), "does not match") {
		t.Fatalf("listed ID with another key: %v", e)
	}

	out, mf = initNet("--shards", "2")
	if e := config(out, "newcomer", fresh, filepath.Join(t.TempDir(), "y.yaml"), follow...); e == nil {
		t.Fatal("static sharded platform accepted an unlisted member")
	}
	if _, e := shard.Graph(mf, 1, "newcomer", shard.Node{Directory: fresh}); e == nil {
		t.Fatal("static graph for an unlisted member")
	}
	out, mf = initNet("--shards", "1")
	if e := config(out, "newcomer", fresh, filepath.Join(t.TempDir(), "z.yaml")); e == nil {
		t.Fatal("static single chain accepted an unlisted member")
	}
	if g, e := shard.Graph(mf, 1, "s1-v01", shard.Node{Directory: t.TempDir()}); e != nil || uses(g)["s1-producer"] != "protocol/composed/poa/sealer" {
		t.Fatalf("single chain member graph: %v", e)
	}
}
