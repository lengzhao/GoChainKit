package integration_test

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
	"github.com/lengzhao/GoChainKit/assembly"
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
	"github.com/lengzhao/pluginkit/build"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReferencePresetProductionAndReopen(t *testing.T) {
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "reference-test-password")
	raw, e := os.ReadFile("../../presets/pow-reference.yaml")
	if e != nil {
		t.Fatal(e)
	}
	cfg := strings.ReplaceAll(string(raw), "data/", filepath.ToSlash(t.TempDir())+"/")
	cfg = strings.ReplaceAll(cfg, "/tcp/19301", "/tcp/0")
	cfg = strings.ReplaceAll(cfg, "127.0.0.1:8084", "127.0.0.1:0")
	cfg = strings.ReplaceAll(cfg, "interval: 1s", "interval: 20ms")
	var previous core.ID
	for run := 0; run < 2; run++ {
		node, result, e := assembly.Load(context.Background(), strings.NewReader(cfg))
		if e != nil {
			t.Fatal(e)
		}
		ledger, e := build.RequireByID[core.Ledger](result, "ledger", "ledger")
		if e != nil {
			t.Fatal(e)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- node.Run(ctx) }()
		deadline := time.After(5 * time.Second)
		tick := time.NewTicker(10 * time.Millisecond)
		ready := false
		for !ready {
			select {
			case e := <-done:
				cancel()
				tick.Stop()
				t.Fatalf("node exited: %v", e)
			case <-deadline:
				cancel()
				<-done
				tick.Stop()
				t.Fatal("no production")
			case <-tick.C:
				h, e := ledger.Head(ctx)
				if e == nil {
					b, e := ledger.Block(ctx, h)
					if e == nil {
						p, e := build.RequireByID[interface {
							BlockHeight(core.Block) (uint64, error)
						}](result, "protocol", "protocol")
						if e != nil {
							t.Fatal(e)
						}
						height, e := p.BlockHeight(b)
						ready = e == nil && height > 0 && h != previous
						if ready {
							previous = h
						}
					}
				}
			}
		}
		tick.Stop()
		cancel()
		if e = <-done; e != nil {
			t.Fatal(e)
		}
	}
}
