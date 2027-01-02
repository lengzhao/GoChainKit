package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/shard/accountbatchbft"

	_ "github.com/lengzhao/GoChainKit/api"
	_ "github.com/lengzhao/GoChainKit/api/height"
	_ "github.com/lengzhao/GoChainKit/api/http"
	_ "github.com/lengzhao/GoChainKit/api/http/account"
	_ "github.com/lengzhao/GoChainKit/api/http/height"
	_ "github.com/lengzhao/GoChainKit/api/http/ops"
	_ "github.com/lengzhao/GoChainKit/api/metrics"
	_ "github.com/lengzhao/GoChainKit/builder"
	_ "github.com/lengzhao/GoChainKit/builder/selector"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardkeys "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/keys"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/workspace"
	_ "github.com/lengzhao/GoChainKit/consensus"
	_ "github.com/lengzhao/GoChainKit/contract"
	_ "github.com/lengzhao/GoChainKit/keystore"
	_ "github.com/lengzhao/GoChainKit/keystore/ed25519"
	_ "github.com/lengzhao/GoChainKit/keystore/secret"
	_ "github.com/lengzhao/GoChainKit/keystore/signer"
	_ "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/model/account"
	_ "github.com/lengzhao/GoChainKit/network"
	_ "github.com/lengzhao/GoChainKit/network/identity"
	_ "github.com/lengzhao/GoChainKit/network/router"
	_ "github.com/lengzhao/GoChainKit/node"
	_ "github.com/lengzhao/GoChainKit/node/application"
	"github.com/lengzhao/GoChainKit/node/assembly"
	_ "github.com/lengzhao/GoChainKit/node/capabilities"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/batchbft"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	_ "github.com/lengzhao/GoChainKit/replication"
	_ "github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/shard"
	shardaccount "github.com/lengzhao/GoChainKit/shard/account"
	_ "github.com/lengzhao/GoChainKit/shard/accountpoa"
	_ "github.com/lengzhao/GoChainKit/storage"
	_ "github.com/lengzhao/GoChainKit/storage/backend"
	_ "github.com/lengzhao/GoChainKit/storage/journal"
	"github.com/lengzhao/pluginkit/app/launch"
	"github.com/lengzhao/pluginkit/build"
)

// TestInitGeneratesAssemblableNetwork covers the generated identities,
// manifest, layout and node graphs; the multi-process run is
// scripts/shardnet-verify.sh.
func TestInitGeneratesAssemblableNetwork(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "net")
	if e := runInit(ctx, []string{"--out", out, "--shards", "2", "--validators", "4", "--accounts", "2", "--genesis-time", "1700000000", "--p2p-port", "29000", "--api-port", "28000"}); e != nil {
		t.Fatal(e)
	}
	mf, e := shard.Load(filepath.Join(out, "platform.yaml"))
	if e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(filepath.Join(out, "network.json"))
	if e != nil {
		t.Fatal(e)
	}
	var layout workspace.Layout
	if e = json.Unmarshal(raw, &layout); e != nil {
		t.Fatal(e)
	}
	if layout.PlatformID != shard.PlatformHex(mf) || len(layout.Shards) != 2 || mf.Quorum != 3 {
		t.Fatalf("layout %+v", layout)
	}
	peers := map[string]bool{}
	for _, sl := range layout.Shards {
		if sl.Network != mf.Network(sl.ID) || len(sl.Nodes) != 4 || len(sl.Faucet.Accounts) != 2 || len(mf.Shards[sl.ID-1].Allocations) != 2 {
			t.Fatalf("shard %d layout %+v", sl.ID, sl)
		}
		for i, n := range sl.Nodes {
			peers[n.PeerID] = true
			if want := 29000 + 100*int(sl.ID-1) + i; !strings.HasSuffix(n.P2P, "/tcp/"+itoa(want)) || n.API != "http://127.0.0.1:"+itoa(28000+100*int(sl.ID-1)+i) {
				t.Fatalf("ports %+v", n)
			}
			// The keystore holds the manifest member's consensus key.
			key, pid, e := identityOf(ctx, n.Directory, false)
			if e != nil || pid != n.PeerID || !bytes.Equal(key.Bytes, mf.Shards[sl.ID-1].Members[i].Key.Bytes) {
				t.Fatalf("identity of %s: %v", n.Member, e)
			}
			cfg, e := os.ReadFile(n.Config)
			if e != nil {
				t.Fatal(e)
			}
			// Seeds: the other members, one reverse dial to a follower, every
			// member of the other shard it follows as a full node, and the
			// other 7 full nodes' expansion bases.
			if c := strings.Count(string(cfg), "/p2p/"); c != 3+1+4+7 || n.Verify != shard.VerifyFull || len(n.Follow) != 1 || n.Expand == nil {
				t.Fatalf("%s has %d seeds", n.Member, c)
			}
			other := layout.Shards[2-sl.ID].Nodes[i]
			if len(other.Follow) != 1 || other.Follow[0].Shard != sl.ID || !strings.Contains(string(cfg), other.Follow[0].P2P+"/p2p/"+other.PeerID) {
				t.Fatalf("%s lacks a reverse seed to the listener for shard %d", n.Member, sl.ID)
			}
			if !strings.Contains(string(cfg), mf.Network(sl.ID)) || !strings.Contains(string(cfg), "unlocked: true") || !strings.Contains(string(cfg), "maxTransactions: 4000") {
				t.Fatalf("%s config:\n%s", n.Member, cfg)
			}
			// Assembly opens chain.db and is never closed here; leave s2-v02 for
			// the config regeneration below, which uses the same directory.
			if n.Member != "s2-v02" {
				assemble(t, n.Config, mf, sl.ID)
			}
		}
	}
	if len(peers) != 8 {
		t.Fatal("peer IDs are not unique")
	}
	// The same faucet accounts are funded independently on every shard.
	for i, a := range layout.Shards[1].Faucet.Accounts {
		if b := layout.Shards[0].Faucet.Accounts[i]; a != b || mf.Shards[0].Allocations[i].Address != mf.Shards[1].Allocations[i].Address {
			t.Fatal("faucet accounts differ between shards", a, b)
		}
	}
	if e = runInit(ctx, []string{"--out", out}); e == nil {
		t.Fatal("init overwrote an existing network")
	}

	// config: regenerate one member's graph from the manifest and its keystore.
	node := layout.Shards[1].Nodes[2]
	target := filepath.Join(t.TempDir(), "node.yaml")
	if e = runConfig(ctx, []string{"--manifest", layout.Manifest, "--shard", "2", "--member", node.Member, "--dir", node.Directory, "--out", target, "--seed", layout.Shards[1].Nodes[0].P2P + "/p2p/" + layout.Shards[1].Nodes[0].PeerID, "--verify", "local"}); e == nil || !strings.Contains(e.Error(), "no API endpoints for neighbor shard 1") {
		t.Fatal("config without neighbor endpoints:", e)
	}
	if e = runConfig(ctx, []string{"--manifest", layout.Manifest, "--shard", "2", "--member", node.Member, "--dir", node.Directory, "--out", target, "--seed", layout.Shards[1].Nodes[0].P2P + "/p2p/" + layout.Shards[1].Nodes[0].PeerID, "--verify", "local", "--neighbor", "1=" + layout.Shards[0].Nodes[0].API, "--trusted", "1=" + layout.Shards[0].Nodes[1].Follow[0].API}); e != nil {
		t.Fatal(e)
	}
	if cfg, _ := os.ReadFile(target); !strings.Contains(string(cfg), layout.Shards[0].Nodes[0].API) || !strings.Contains(string(cfg), "replication/neighbor") {
		t.Fatalf("config lacks the neighbor service:\n%s", cfg)
	}
	assemble(t, target, mf, 2)
	other := layout.Shards[1].Nodes[3]
	if e = runConfig(ctx, []string{"--manifest", layout.Manifest, "--shard", "2", "--member", node.Member, "--dir", other.Directory, "--out", filepath.Join(t.TempDir(), "x.yaml")}); e == nil || !strings.Contains(e.Error(), "does not match") {
		t.Fatalf("accepted another member's keystore: %v", e)
	}
	if e = runConfig(ctx, []string{"--manifest", layout.Manifest, "--shard", "1", "--member", node.Member, "--dir", node.Directory}); e == nil {
		t.Fatal("accepted a member of another shard")
	}

	// keygen: a fresh, independent member identity.
	dir := filepath.Join(t.TempDir(), "member")
	if e = runKeygen(ctx, []string{"--dir", dir}); e != nil {
		t.Fatal(e)
	}
	if _, _, e = identityOf(ctx, dir, false); e != nil {
		t.Fatal(e)
	}
}

func assemble(t *testing.T, path string, mf *shard.Manifest, id uint64) {
	t.Helper()
	f, e := os.Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	_, result, e := assembly.Load(context.Background(), f)
	if e != nil {
		t.Fatal(path, e)
	}
	if _, e = build.RequireByID[launch.InvocationReceiver](result, "application entry", "main"); e != nil {
		t.Fatal(e)
	}
	// A full-verification graph runs every shard under its prefix; a
	// local or one-shard graph runs id unprefixed.
	shards := map[uint64]string{id: "protocol"}
	if _, e := build.RequireByID[*composed.Protocol](result, "protocol", "protocol"); e != nil {
		shards = map[uint64]string{}
		for _, j := range mf.IDs() {
			shards[j] = shard.ShardPrefix(j) + "protocol"
		}
	}
	// The binding derived offline (wallets) is the one the
	// assembled node signs under, and the model runs in shard mode.
	_, bindings, e := shard.Identities(mf)
	if e != nil {
		t.Fatal(e)
	}
	for j, name := range shards {
		p, e := build.RequireByID[*composed.Protocol](result, "protocol", name)
		if e != nil {
			t.Fatal(e)
		}
		if got := p.Protocol().Network; got != mf.Network(j) {
			t.Fatalf("assembled network %q, want %q", got, mf.Network(j))
		}
		block, _, err := p.Genesis(t.Context())
		if err != nil || block.ID() != bindings[j].ID {
			t.Fatalf("shard %d offline/online genesis mismatch: %v", j, err)
		}
		if mf.Profile == accountbatchbft.Name {
			checkBatchBFTWrapper(t, result, strings.TrimSuffix(name, "protocol"), p)
		}
		engine := p.ExecutionModel().(*account.Engine)
		if string(engine.Chain()) != string(bindings[j].Binding) {
			t.Fatalf("shard %d: assembled chain differs from the derived binding", j)
		}
		if engine.PlatformID() == nil {
			t.Fatalf("shard %d: model not in shard mode", j)
		}
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

// TestInitWithContracts: --contracts fixes contract/vm in the manifest, node
// graphs assemble the runtime and journals, and the offline bindings (claim
// verifiers, wallets) equal the chain the contract-enabled node signs under.
func TestInitWithContracts(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "net")
	if e := runInit(ctx, []string{"--out", out, "--shards", "2", "--validators", "1", "--accounts", "1", "--contracts", "--cross-send-gas", "80000", "--cross-byte-gas", "4", "--cross-max-input", "900", "--genesis-time", "1700000000", "--p2p-port", "29200", "--api-port", "28200"}); e != nil {
		t.Fatal(e)
	}
	mf, e := shard.Load(filepath.Join(out, "platform.yaml"))
	if e != nil {
		t.Fatal(e)
	}
	if mf.Contracts.Runtime != shard.ContractRuntime || mf.Contracts.CrossSendGas != 80000 || mf.Contracts.CrossByteGas != 4 || mf.Contracts.CrossMaxInput != 900 {
		t.Fatalf("manifest contracts %+v", mf.Contracts)
	}
	implicit := *mf
	implicit.Contracts.CrossSendGas = 0
	implicit.Contracts.CrossByteGas = 0
	implicit.Contracts.CrossMaxInput = 0
	explicit := implicit
	explicit.Contracts.CrossSendGas = 20000
	explicit.Contracts.CrossMaxInput = 768
	if implicit.PlatformID() != explicit.PlatformID() || implicit.PlatformID() == mf.PlatformID() {
		t.Fatal("incorrect cross-send-gas platform binding")
	}
	plain := *mf
	plain.Contracts = shard.Contracts{}
	with, e := shard.Bindings(mf)
	if e != nil {
		t.Fatal(e)
	}
	without, e := shard.Bindings(&plain)
	if e != nil {
		t.Fatal(e)
	}
	if string(with[0].Binding) == string(without[0].Binding) {
		t.Fatal("contracts do not change the binding")
	}
	for s := range uint64(2) {
		cfg := filepath.Join(out, "nodes", "s"+itoa(int(s+1))+"-v00", "node.yaml")
		data, e := os.ReadFile(cfg)
		if e != nil {
			t.Fatal(e)
		}
		for _, want := range []string{"use: contract/vm", "crossSendGas: 80000", "crossByteGas: 4", "crossMaxInput: 900", "use: storage/journal", "contracts: s1-contracts", "contracts: s2-contracts", "maxRequestBytes:"} {
			if !strings.Contains(string(data), want) {
				t.Fatalf("shard %d config lacks %q", s, want)
			}
		}
		assemble(t, cfg, mf, s+1)
	}
	bad := *mf
	bad.Contracts = shard.Contracts{Runtime: "evm"}
	if e = bad.Validate(); e == nil {
		t.Fatal("unknown contract runtime accepted")
	}
}

// TestInitFees: --fee sets each chain's initial fee table entry in the
// manifest and node graphs; chains with different fees bind differently;
// malformed, duplicate or out-of-range values are refused before any output.
func TestInitFees(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "net")
	if e := runInit(ctx, []string{"--out", out, "--shards", "2", "--validators", "1", "--accounts", "1", "--fee", "1:1", "--fee", "2:2", "--genesis-time", "1700000000", "--p2p-port", "29400", "--api-port", "28400"}); e != nil {
		t.Fatal(e)
	}
	mf, e := shard.Load(filepath.Join(out, "platform.yaml"))
	if e != nil {
		t.Fatal(e)
	}
	if mf.Shards[0].Fees != (shard.Fees{GasPrice: assetcap.Units(1)}) || mf.Shards[1].Fees != (shard.Fees{GasPrice: assetcap.Units(2)}) {
		t.Fatalf("fees %+v %+v", mf.Shards[0].Fees, mf.Shards[1].Fees)
	}
	for s := range uint64(2) {
		cfg := filepath.Join(out, "nodes", "s"+itoa(int(s+1))+"-v00", "node.yaml")
		data, e := os.ReadFile(cfg)
		if e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(string(data), `gasPrice: "`+[]string{"1", "2"}[s]+`"`) {
			t.Fatalf("shard %d config lacks its fees:\n%s", s, data)
		}
	}
	plain := *mf
	plain.Shards = append([]shard.Shard(nil), mf.Shards...)
	plain.Shards[1].Fees = shard.Fees{}
	with, e := shard.Bindings(mf)
	if e != nil {
		t.Fatal(e)
	}
	without, e := shard.Bindings(&plain)
	if e != nil {
		t.Fatal(e)
	}
	// Fee configuration changes the executing shard only.
	if string(with[1].Binding) == string(without[1].Binding) {
		t.Fatal("chain fees do not enter the binding")
	}
	dynamic := *mf
	dynamic.Shards = append([]shard.Shard(nil), mf.Shards...)
	dynamic.Shards[1].Dynamic = &shard.FeeBounds{Min: assetcap.Units(1), Max: assetcap.Units(100)}
	priced, err := shard.Bindings(&dynamic)
	if err != nil {
		t.Fatal(err)
	}
	if dynamic.PlatformID() != mf.PlatformID() || string(with[0].Binding) != string(priced[0].Binding) || string(with[1].Binding) == string(priced[1].Binding) {
		t.Fatal("dynamic fee binding must be local to shard 2")
	}
	for i, bad := range [][]string{{"--dynamic-fee", "2:10:0:30"}, {"--dynamic-fee", "1:40:10:30"}, {"--dynamic-fee", "1:20:10:30", "--fee", "1:20"}, {"--fee", "3:1"}, {"--fee", "0:1"}, {"--fee", "1:1:1"}, {"--fee", "1:1", "--fee", "1:2"}, {"--fee", "0:-1:1:1"}, {"--fee", "x"}} {
		dir := filepath.Join(t.TempDir(), "bad")
		args := append([]string{"--out", dir, "--shards", "2", "--validators", "1", "--accounts", "1"}, bad...)
		if e := runInit(ctx, args); e == nil {
			t.Fatalf("case %d %v accepted", i, bad)
		}
		if _, e := os.Stat(dir); e == nil {
			t.Fatalf("case %d left output behind", i)
		}
	}
}

func TestInitRejectsStalledPoAHorizon(t *testing.T) {
	for _, slots := range []string{"2", "3"} {
		out := filepath.Join(t.TempDir(), "net")
		err := runInit(t.Context(), []string{"--out", out, "--publicity-slots", slots})
		if err == nil || !strings.Contains(err.Error(), "at least 4 for 3 validators") {
			t.Fatalf("slots %s: %v", slots, err)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("unexpected output", err)
		}
	}
}

func TestRootOnlyNetworkUsesShardOne(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	out := filepath.Join(t.TempDir(), "root")
	if err := runInit(context.Background(), []string{"--out", out, "--publicity-slots", "4", "--accounts", "1", "--genesis-time", "1700000000"}); err != nil {
		t.Fatal(err)
	}
	mf, err := shard.Load(filepath.Join(out, "platform.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = mf.Shard(0); err == nil {
		t.Fatal("shard zero accepted in root-only network")
	}
	if len(mf.Shards) != 1 || mf.Shards[0].ID != 1 || len(mf.Shards[0].Members) != 3 || len(mf.Neighbors(1)) != 0 {
		t.Fatal("invalid root layout")
	}
	graph, err := os.ReadFile(filepath.Join(out, "nodes", "s1-v00", "node.yaml"))
	if err != nil || !bytes.Contains(graph, []byte("requireJoined: true")) {
		t.Fatalf("full node must wait for ledger join: %v", err)
	}
	assemble(t, filepath.Join(out, "nodes", "s1-v00", "node.yaml"), mf, 1)
}

func TestInitElection(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "gov")
	if e := runInit(ctx, []string{"--out", out, "--shards", "3", "--validators", "4", "--accounts", "1", "--delay-seconds", "6", "--election", "20:4:100:1000", "--local", "1", "--genesis-time", "1700000000", "--p2p-port", "29500", "--api-port", "28500", "--follow-p2p-port", "39500", "--follow-api-port", "38500"}); e != nil {
		t.Fatal(e)
	}
	mf, e := shard.Load(filepath.Join(out, "platform.yaml"))
	if e != nil {
		t.Fatal(e)
	}
	if c := (shardaccount.Assembly{}).ChainConfig(mf, 1).Election; c.MinSelfStake != assetcap.Units(1000) {
		t.Fatalf("root threshold %+v", c)
	}
	if c := (shardaccount.Assembly{}).ChainConfig(mf, 3).Election; c.MinSelfStake != assetcap.Units(100) || c.TermSlots != 20 || c.Seats != 4 {
		t.Fatalf("shard 3 election %+v", c)
	}
	// Full verification binds every shard's members under its prefix; the
	// last member of each shard verifies locally and binds its own only.
	for _, c := range []struct {
		id      uint64
		member  string
		binding []string
	}{{1, "v00", []string{"s1-members-binding", "s2-members-binding", "s3-members-binding"}}, {3, "v00", []string{"s3-members-binding"}}, {3, "v03", []string{"\nmembers-binding:"}}} {
		cfg := filepath.Join(out, "nodes", "s"+itoa(int(c.id))+"-"+c.member, "node.yaml")
		data, e := os.ReadFile(cfg)
		if e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(string(data), "governed-members") {
			t.Fatalf("shard %d %s config lacks governed members:\n%s", c.id, c.member, data)
		}
		for _, b := range c.binding {
			if !strings.Contains(string(data), b) {
				t.Fatalf("shard %d %s config lacks %q", c.id, c.member, b)
			}
		}
		assemble(t, cfg, mf, c.id)
	}
	for i, bad := range []string{"20:4:100:99", "0:4:10:10", "20:4:0:10", "6:4:10:10", "1:2:3"} {
		dir := filepath.Join(t.TempDir(), "bad")
		if e := runInit(ctx, []string{"--out", dir, "--shards", "2", "--validators", "1", "--accounts", "1", "--delay-seconds", "6", "--election", bad}); e == nil {
			t.Fatalf("case %d %q accepted", i, bad)
		}
		if _, e := os.Stat(dir); e == nil {
			t.Fatalf("case %d left output behind", i)
		}
	}
}

func TestInitBatchBFT(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	out := filepath.Join(t.TempDir(), "net")
	args := []string{"--out", out, "--profile", "account-batchbft", "--election", "default:21:1:1", "--accounts", "0", "--publicity-slots", "24"}
	if err := runInit(t.Context(), append(args, "--delay-seconds", "40")); err == nil {
		t.Fatal("accepted K below batch size")
	}
	if err := runInit(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	mf, err := shard.Load(filepath.Join(out, "platform.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if mf.Profile != accountbatchbft.Name || mf.Delay() != 150 || mf.CheckpointSlots != 24 || mf.Election.TermSlots != 480 || mf.Quorum != 15 {
		t.Fatal("unexpected BatchBFT manifest")
	}
	assemble(t, filepath.Join(out, "nodes", "s1-v00", "node.yaml"), mf, 1)
}

func TestInitCustomBatchBFTTiming(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	out := filepath.Join(t.TempDir(), "custom")
	args := []string{"--out", out, "--profile", "account-batchbft", "--election", "320:21:1:1", "--accounts", "0", "--slot-seconds", "3", "--delay-seconds", "225", "--checkpoint-slots", "8", "--publicity-slots", "8"}
	for _, bad := range [][]string{{"--delay-seconds", "0"}, {"--publicity-slots", "0"}, {"--election", "0:21:1:1"}, {"--checkpoint-slots", "0"}, {"--delay-seconds", "224"}, {"--election", "321:21:1:1"}, {"--publicity-slots", "7"}} {
		if err := runInit(t.Context(), append(args, bad...)); err == nil {
			t.Fatal("accepted", bad)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("created output before timing validation")
		}
	}
	if err := runInit(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	mf, err := shard.Load(filepath.Join(out, "platform.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if mf.SlotSeconds != 3 || mf.Delay() != 75 || mf.CheckpointSlots != 8 || mf.Election.TermSlots != 320 {
		t.Fatal("custom timing lost")
	}
	assemble(t, filepath.Join(out, "nodes", "s1-v00", "node.yaml"), mf, 1)
}

func TestSourcePreset(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	run := func(path string, flags ...string) error {
		return runInit(t.Context(), append([]string{"--out", path, "--validators", "1", "--accounts", "0", "--source", "--genesis-time", "1700000000"}, flags...))
	}
	dir := t.TempDir()
	t.Setenv("GCK_WORKER", "")
	if err := run(filepath.Join(dir, "missing")); err == nil || !strings.Contains(err.Error(), "GCK_WORKER") {
		t.Fatalf("expected missing worker, got %v", err)
	}
	t.Setenv("GCK_WORKER", "sha256:"+strings.Repeat("a", 64))
	if err := run(filepath.Join(dir, "zero"), "--source-window", "0"); err == nil {
		t.Fatal("accepted zero window")
	}
	path := filepath.Join(dir, "default")
	if err := run(path); err != nil {
		t.Fatal(err)
	}
	mf, err := shard.Load(filepath.Join(path, "platform.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if mf.Contracts.SourceWindow != 30 || mf.Contracts.Runtime != shard.ContractRuntime {
		t.Fatal(mf.Contracts)
	}
	id := mf.PlatformID()
	mf.Contracts.SourceWindow = 4
	if mf.PlatformID() == id {
		t.Fatal("unbound window")
	}
}

func TestInitSPCContractShard(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	out := filepath.Join(t.TempDir(), "net")
	args := []string{"--out", out, "--shards", "2", "--accounts", "0", "--validators", "1", "--spc-contract-shard", "2"}
	for _, extra := range [][]string{nil, {"--contracts", "--spc-contract-shard", "0"}, {"--contracts", "--spc-contract-shard", "3"}, {"--source", "--spc-contract-shard", "2"}} {
		if err := runInit(t.Context(), append(args, extra...)); err == nil {
			t.Fatalf("accepted %v", extra)
		}
	}
	if err := runInit(t.Context(), append(args, "--contracts")); err != nil {
		t.Fatal(err)
	}
	mf, err := shard.Load(filepath.Join(out, "platform.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if mf.Shards[0].SPCContracts || !mf.Shards[1].SPCContracts {
		t.Fatal("SPC settings lost or applied to another shard")
	}
}

func TestInitSPCTransferShard(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "test-password")
	out := filepath.Join(t.TempDir(), "net")
	args := []string{"--out", out, "--shards", "2", "--accounts", "0", "--validators", "1", "--spc-transfer-shard"}
	for _, bad := range [][]string{{"0"}, {"1"}, {"3"}, {"2", "--spc-transfer-shard", "2"}} {
		if err := runInit(t.Context(), append(args, bad...)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	if err := runInit(t.Context(), append(args, "2")); err != nil {
		t.Fatal(err)
	}
	m, err := shard.Load(filepath.Join(out, "platform.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Shards[0].SPCTransfers || !m.Shards[1].SPCTransfers || m.Shards[1].SPCContracts {
		t.Fatal("incorrect SPC capabilities")
	}
}
