package storage_test

import (
	"context"
	"os"
	"testing"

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
	"github.com/lengzhao/GoChainKit/plugins/storage"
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
	"github.com/lengzhao/GoChainKit/storage/backend"
	_ "github.com/lengzhao/GoChainKit/storage/backend"
	_ "github.com/lengzhao/GoChainKit/validator/static"
	"github.com/lengzhao/pluginkit/build"
)

// TestDrillWriteLegacyFormat is a helper for scripts/production-drill.sh, not
// a regression test: it opens the ledger of a stopped node configuration and
// writes an old-format copy for the migration drill. It is skipped unless
//
//	GCK_DRILL_LEGACY_CONFIG  node configuration (the node must be stopped)
//	GCK_DRILL_LEGACY_OUT     new Bolt file to create
//	GCK_DRILL_LEGACY_FORMAT  2, 3 or 4 (default 4)
//
// are set. GCK_DRILL_LEGACY_LEDGER selects the ledger plugin (default ledger).
func TestDrillWriteLegacyFormat(t *testing.T) {
	config, out := os.Getenv("GCK_DRILL_LEGACY_CONFIG"), os.Getenv("GCK_DRILL_LEGACY_OUT")
	if config == "" || out == "" {
		t.Skip("set GCK_DRILL_LEGACY_CONFIG and GCK_DRILL_LEGACY_OUT to write a legacy ledger copy")
	}
	format := os.Getenv("GCK_DRILL_LEGACY_FORMAT")
	if format == "" {
		format = "4"
	}
	id := os.Getenv("GCK_DRILL_LEGACY_LEDGER")
	if id == "" {
		id = "ledger"
	}
	if _, err := os.Lstat(out); err == nil {
		t.Fatalf("%s already exists", out)
	}
	ctx := context.Background()
	f, err := os.Open(config)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := assembly.Decode(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	ledger, result, err := build.Build[*storage.KVStore](ctx, cfg.Plugins, id)
	if err != nil {
		t.Fatal(err)
	}
	// Start dependencies before dependants, stop in reverse (as the
	// gochainkit-storage maintenance commands do).
	var started []core.Lifecycle
	defer func() {
		for i := len(started) - 1; i >= 0; i-- {
			if err := started[i].Stop(context.Background()); err != nil {
				t.Error(err)
			}
		}
	}()
	for _, instance := range result.Instances {
		if c, ok := instance.Value.(core.Lifecycle); ok {
			if err := c.Start(ctx); err != nil {
				t.Fatalf("start %s: %v", instance.ID, err)
			}
			started = append(started, c)
		}
	}
	dst, err := backend.NewBolt(backend.BoltConfig{Path: out})
	if err != nil {
		t.Fatal(err)
	}
	storage.WriteLegacyCopy(t, ledger, dst, format)
	t.Logf("wrote format-%s copy of %s to %s", format, config, out)
}
