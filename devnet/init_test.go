package devnet

import (
	"bytes"
	"context"
	_ "github.com/lengzhao/GoChainKit/adapter/bitcoin"
	_ "github.com/lengzhao/GoChainKit/adapter/ethereum"
	_ "github.com/lengzhao/GoChainKit/api"
	_ "github.com/lengzhao/GoChainKit/api/http"
	_ "github.com/lengzhao/GoChainKit/api/http/account"
	_ "github.com/lengzhao/GoChainKit/api/http/bitcoin"
	_ "github.com/lengzhao/GoChainKit/api/http/evm"
	_ "github.com/lengzhao/GoChainKit/api/http/height"
	_ "github.com/lengzhao/GoChainKit/api/http/ops"
	_ "github.com/lengzhao/GoChainKit/api/http/utxo"
	_ "github.com/lengzhao/GoChainKit/archive/transactions"
	"github.com/lengzhao/GoChainKit/assembly"
	_ "github.com/lengzhao/GoChainKit/body/materializer"
	_ "github.com/lengzhao/GoChainKit/body/remote"
	_ "github.com/lengzhao/GoChainKit/choice/authority"
	_ "github.com/lengzhao/GoChainKit/identity/libp2p"
	_ "github.com/lengzhao/GoChainKit/keystore"
	_ "github.com/lengzhao/GoChainKit/message/router"
	_ "github.com/lengzhao/GoChainKit/model/account"
	_ "github.com/lengzhao/GoChainKit/model/bitcoin"
	_ "github.com/lengzhao/GoChainKit/model/evm"
	_ "github.com/lengzhao/GoChainKit/model/utxo"
	_ "github.com/lengzhao/GoChainKit/node"
	_ "github.com/lengzhao/GoChainKit/plugins/application"
	_ "github.com/lengzhao/GoChainKit/plugins/builder"
	_ "github.com/lengzhao/GoChainKit/plugins/consensus"
	_ "github.com/lengzhao/GoChainKit/plugins/mempool"
	_ "github.com/lengzhao/GoChainKit/plugins/network"
	_ "github.com/lengzhao/GoChainKit/plugins/replication"
	_ "github.com/lengzhao/GoChainKit/plugins/secret"
	_ "github.com/lengzhao/GoChainKit/plugins/selector"
	_ "github.com/lengzhao/GoChainKit/plugins/storage"
	_ "github.com/lengzhao/GoChainKit/plugins/storage/admin"
	_ "github.com/lengzhao/GoChainKit/protocol/composed"
	_ "github.com/lengzhao/GoChainKit/protocol/kv"
	_ "github.com/lengzhao/GoChainKit/protocol/powkv"
	_ "github.com/lengzhao/GoChainKit/query/height"
	_ "github.com/lengzhao/GoChainKit/rules/poa"
	_ "github.com/lengzhao/GoChainKit/rules/pow"
	_ "github.com/lengzhao/GoChainKit/runtime/metrics"
	_ "github.com/lengzhao/GoChainKit/seal/authority"
	_ "github.com/lengzhao/GoChainKit/service/transactions"
	_ "github.com/lengzhao/GoChainKit/signer/ed25519"
	_ "github.com/lengzhao/GoChainKit/signer/keystore"
	_ "github.com/lengzhao/GoChainKit/state/journal"
	_ "github.com/lengzhao/GoChainKit/storage/backend"
	_ "github.com/lengzhao/GoChainKit/validator/static"
	"github.com/lengzhao/pluginkit/app/launch"
	"github.com/lengzhao/pluginkit/build"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInitializeThreeIndependentNodesAndReuse(t *testing.T) {
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "test-password")
	ctx := context.Background()
	root := t.TempDir()
	cfg := Config{Directory: filepath.Join(root, "network"), DataRoot: filepath.Join(root, "data"), GenesisTime: time.Now().Unix()}
	manifest, err := Initialize(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Nodes) != 3 {
		t.Fatal(manifest)
	}
	peers, addresses := map[string]bool{}, map[string]bool{}
	for _, node := range manifest.Nodes {
		if peers[node.PeerID] || addresses[node.Address] {
			t.Fatal("identity reused")
		}
		peers[node.PeerID] = true
		addresses[node.Address] = true
		file, err := os.Open(node.Config)
		if err != nil {
			t.Fatal(err)
		}
		_, result, err := assembly.Load(ctx, file)
		file.Close()
		if err != nil {
			t.Fatal("configuration does not assemble", err)
		}
		if _, err := build.RequireByID[launch.InvocationReceiver](result, "application entry", "main"); err != nil {
			t.Fatal("generated configuration lacks an invocation-aware main", err)
		}
	}
	again, err := Initialize(ctx, cfg)
	if err != nil || again.Nodes[0] != manifest.Nodes[0] {
		t.Fatal("restart changed identity", again, err)
	}
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "wrong-password")
	if _, err = Initialize(ctx, cfg); err == nil {
		t.Fatal("wrong password accepted")
	}
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "test-password")
	if err = os.WriteFile(manifest.Nodes[0].Config, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Initialize(ctx, cfg); err == nil {
		t.Fatal("modified config accepted")
	}
}

func TestPartialInitializationRefused(t *testing.T) {
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "test-password")
	root := t.TempDir()
	directory := filepath.Join(root, "network")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "node1.yaml"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Initialize(context.Background(), Config{Directory: directory, DataRoot: filepath.Join(root, "data"), GenesisTime: 1}); err == nil {
		t.Fatal("partial initialization accepted")
	}
}

func TestGeneratedAPIListenDefaultsAndOverride(t *testing.T) {
	for _, tc := range []struct{ listen, want string }{{"", "127.0.0.1:8080"}, {"0.0.0.0:8080", "0.0.0.0:8080"}} {
		data, err := configuration(Config{DataRoot: t.TempDir(), APIListen: tc.listen}, Manifest{}, Node{Name: "node1"})
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := assembly.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		got := cfg.Plugins["api"].(map[string]any)["config"].(map[string]any)["listen"]
		if got != tc.want {
			t.Fatalf("got %v want %s", got, tc.want)
		}
	}
}
