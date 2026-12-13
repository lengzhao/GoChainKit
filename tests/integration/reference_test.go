package integration_test

import (
	"context"
	_ "github.com/lengzhao/GoChainKit/api"
	_ "github.com/lengzhao/GoChainKit/api/height"
	_ "github.com/lengzhao/GoChainKit/api/http"
	_ "github.com/lengzhao/GoChainKit/api/http/account"
	_ "github.com/lengzhao/GoChainKit/api/http/bitcoin"
	_ "github.com/lengzhao/GoChainKit/api/http/evm"
	_ "github.com/lengzhao/GoChainKit/api/http/height"
	_ "github.com/lengzhao/GoChainKit/api/http/ops"
	_ "github.com/lengzhao/GoChainKit/api/http/utxo"
	_ "github.com/lengzhao/GoChainKit/api/metrics"
	_ "github.com/lengzhao/GoChainKit/api/transactions"
	_ "github.com/lengzhao/GoChainKit/builder"
	_ "github.com/lengzhao/GoChainKit/builder/selector"
	_ "github.com/lengzhao/GoChainKit/consensus"
	"github.com/lengzhao/GoChainKit/core"
	_ "github.com/lengzhao/GoChainKit/keystore"
	_ "github.com/lengzhao/GoChainKit/keystore/ed25519"
	_ "github.com/lengzhao/GoChainKit/keystore/secret"
	_ "github.com/lengzhao/GoChainKit/keystore/signer"
	_ "github.com/lengzhao/GoChainKit/mempool"
	_ "github.com/lengzhao/GoChainKit/model/account"
	_ "github.com/lengzhao/GoChainKit/model/bitcoin"
	_ "github.com/lengzhao/GoChainKit/model/bitcoin/adapter"
	_ "github.com/lengzhao/GoChainKit/model/evm"
	_ "github.com/lengzhao/GoChainKit/model/evm/adapter"
	_ "github.com/lengzhao/GoChainKit/model/utxo"
	_ "github.com/lengzhao/GoChainKit/network"
	_ "github.com/lengzhao/GoChainKit/network/identity"
	_ "github.com/lengzhao/GoChainKit/network/router"
	_ "github.com/lengzhao/GoChainKit/node"
	_ "github.com/lengzhao/GoChainKit/node/application"
	"github.com/lengzhao/GoChainKit/node/assembly"
	_ "github.com/lengzhao/GoChainKit/node/capabilities"
	_ "github.com/lengzhao/GoChainKit/protocol/composed"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	_ "github.com/lengzhao/GoChainKit/protocol/kv"
	_ "github.com/lengzhao/GoChainKit/protocol/powkv"
	_ "github.com/lengzhao/GoChainKit/replication"
	_ "github.com/lengzhao/GoChainKit/replication/body"
	_ "github.com/lengzhao/GoChainKit/replication/materializer"
	_ "github.com/lengzhao/GoChainKit/storage"
	_ "github.com/lengzhao/GoChainKit/storage/admin"
	_ "github.com/lengzhao/GoChainKit/storage/archive"
	_ "github.com/lengzhao/GoChainKit/storage/backend"
	_ "github.com/lengzhao/GoChainKit/storage/journal"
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
