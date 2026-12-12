package assembly

import (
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
	_ "github.com/lengzhao/GoChainKit/body/materializer"
	_ "github.com/lengzhao/GoChainKit/body/remote"
	_ "github.com/lengzhao/GoChainKit/choice/authority"
	"github.com/lengzhao/GoChainKit/core"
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
	"github.com/lengzhao/GoChainKit/protocol/kv"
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
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPresetRunAndReopen(t *testing.T) {
	data, err := os.ReadFile("../presets/single.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.ReplaceAll(string(data), "data/chain.db", filepath.Join(t.TempDir(), "chain.db"))
	cfg = strings.ReplaceAll(cfg, "interval: 1s", "interval: 2ms")
	cfg = strings.ReplaceAll(cfg, "127.0.0.1:8080", "127.0.0.1:0")
	var previous uint64
	for phase := 0; phase < 2; phase++ {
		root, result, err := Load(context.Background(), strings.NewReader(cfg))
		if err != nil {
			t.Fatal(err)
		}
		ledger, err := build.RequireByID[core.Ledger](result, "ledger", "ledger")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		finished := make(chan error, 1)
		go func() { finished <- root.Run(ctx) }()
		deadline := time.NewTimer(5 * time.Second)
		tick := time.NewTicker(time.Millisecond)
		advanced := false
		for !advanced {
			select {
			case err := <-finished:
				cancel()
				t.Fatalf("runtime stopped early: %v", err)
			case <-deadline.C:
				cancel()
				<-finished
				t.Fatal("head did not advance")
			case <-tick.C:
				head, e := ledger.Head(context.Background())
				if e != nil {
					continue
				}
				block, e := ledger.Block(context.Background(), head)
				if e != nil {
					continue
				}
				raw, e := kv.UnwrapBlock(block)
				advanced = e == nil && raw.Header.Height > previous
			}
		}
		tick.Stop()
		deadline.Stop()
		cancel()
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		_, again, err := Load(context.Background(), strings.NewReader(cfg))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := build.RequireByID[core.Lifecycle](again, "ledger", "ledger")
		if err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		reopened, _ := build.RequireByID[core.Ledger](again, "ledger", "ledger")
		head, err := reopened.Head(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		block, err := reopened.Block(context.Background(), head)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := kv.UnwrapBlock(block)
		if err != nil || raw.Header.Height <= previous {
			t.Fatalf("head did not advance: %v", err)
		}
		previous = raw.Header.Height
		if err := lifecycle.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}
func TestInvalidEnvelope(t *testing.T) {
	for _, s := range []string{"root: node\nunknown: true\nplugins: {}", "root: node\nplugins: {}", "root: node\nplugins: {}\n---\nroot: other", strings.Repeat("x", MaxConfigBytes+1)} {
		if _, _, err := Load(context.Background(), strings.NewReader(s)); err == nil {
			t.Fatal("bad configuration accepted")
		}
	}
}

// Flat graphs must use main as their entry point.
type configEntry struct{}

func (*configEntry) Run(context.Context) error { return nil }
func init() {
	pluginkit.Register("test/assembly-entry", func() (*configEntry, error) { return &configEntry{}, nil })
}

func TestLoadFlatMain(t *testing.T) {
	for _, text := range []string{
		"main: {use: test/assembly-entry}",
	} {
		root, _, err := Load(context.Background(), strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		if err := root.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRejectAmbiguousAndMalformedGraphs(t *testing.T) {
	for _, text := range []string{
		"main: {use: node/default}\nmain: {use: node/default}",
		"main: {use: node/default}\n---\nother: {}",
		"1: {use: node/default}",
		"root: node\nplugins: {}\nmain: {use: node/default}",
	} {
		if _, _, err := Load(context.Background(), strings.NewReader(text)); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
}

func TestDecodeRejectsLegacyEnvelope(t *testing.T) {
	if _, err := Decode(strings.NewReader("root: worker\nplugins:\n  worker: {use: test/assembly-entry}")); err == nil {
		t.Fatal("legacy root/plugins envelope accepted")
	}
}

func TestDecodeMaintenanceGraphWithoutMain(t *testing.T) {
	cfg, err := Decode(strings.NewReader("ledger: {use: storage/memory}"))
	if err != nil || cfg.Plugins["ledger"] == nil {
		t.Fatalf("maintenance graph: %v", err)
	}
}
