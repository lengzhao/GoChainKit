package composed_test

import (
	"context"
	"fmt"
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
	"path/filepath"
	"strings"
	"testing"
)

func TestComposedModelsAssembleFromConfig(t *testing.T) {
	for _, model := range []string{"account", "utxo"} {
		t.Run(model, func(t *testing.T) {
			deps := ""
			if model == "account" {
				deps = ", deps: {signatures: verifier}"
			}
			cfg := fmt.Sprintf(`model: {use: model/%s, config: {}%s}
verifier: {use: keystore/ed25519/verifier}
rule: {use: protocol/composed/pow, config: {retargetInterval: 4, targetSpacing: 10, initialReward: "50"}}
protocol:
  use: protocol/composed/pow-protocol
  config: {network: composition, genesisTime: 1700000000, producer: '0300000000000000000000000000000000000000000000000000000000000000'}
  deps: {model: model, rule: rule, choice: rule}
backend: {use: storage/backend/bolt, config: {path: %s}}
ledger: {use: storage/kv, deps: {protocol: protocol, backend: backend}}
executor: {use: protocol/composed/executor, deps: {protocol: protocol, history: ledger}}
pool: {use: mempool/memory, config: {maxTransactions: 100, maxBytes: 2097152}, deps: {protocol: protocol, ledger: ledger}}
selector: {use: builder/selector/fifo, deps: {protocol: protocol}}
builder: {use: builder/basic, config: {maxTransactionBytes: 1048576}, deps: {protocol: protocol, ledger: ledger, pool: pool, selector: selector, executor: executor}}
host: {use: node/coordinator, deps: {protocol: protocol, ledger: ledger, builder: builder, executor: executor, pool: pool}}
keys: {use: keystore/memory}
identity: {use: network/identity, config: {keyID: p2p}, deps: {store: keys}}
network: {use: network/libp2p, config: {listen: [/ip4/127.0.0.1/tcp/0], seeds: []}, deps: {protocol: protocol, identity: identity}}
importer: {use: replication/importer, deps: {protocol: protocol, ledger: ledger, executor: executor, pool: pool}}
router: {use: network/router, deps: {network: network}}
replication: {use: replication/sync, config: {interval: 1s}, deps: {protocol: protocol, ledger: ledger, pool: pool, network: network, router: router, importer: importer}}
consensus: {use: consensus/pow, config: {interval: 1s}, deps: {protocol: protocol, ledger: ledger, builder: builder, importer: importer, replication: replication}}
main: {use: node/default, config: {shutdownTimeout: 5s}, deps: {ledger: ledger, host: host, consensus: consensus, resources: [network, router]}}
`, model, deps, filepath.Join(t.TempDir(), "chain.db"))
			node, results, e := assembly.Load(context.Background(), strings.NewReader(cfg))
			if e != nil {
				t.Fatal(e)
			}
			if node == nil || results == nil {
				t.Fatal("missing root")
			}
		})
	}
}
