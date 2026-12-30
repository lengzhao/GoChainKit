package composed_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	builder "github.com/lengzhao/GoChainKit/builder"
	selector "github.com/lengzhao/GoChainKit/builder/selector"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	bodycap "github.com/lengzhao/GoChainKit/cap/body"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/common/asset"
	consensus "github.com/lengzhao/GoChainKit/consensus"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/utxo"
	network "github.com/lengzhao/GoChainKit/network"
	identity "github.com/lengzhao/GoChainKit/network/identity"
	runtime "github.com/lengzhao/GoChainKit/node"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	pow "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	replication "github.com/lengzhao/GoChainKit/replication"
	remote "github.com/lengzhao/GoChainKit/replication/body"
	materializer "github.com/lengzhao/GoChainKit/replication/materializer"
	storage "github.com/lengzhao/GoChainKit/storage"
	transactions "github.com/lengzhao/GoChainKit/storage/archive"
	"github.com/lengzhao/GoChainKit/tests/routertest"
	"github.com/lengzhao/GoChainKit/tests/signertest"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
)

type composedNode struct {
	ledger  *storage.KVStore
	pool    core.Mempool
	builder core.BlockBuilder
	network *network.Transport
	cancel  context.CancelFunc
	done    chan error
}

func eventually(t *testing.T, check func() bool) {
	t.Helper()
	until := time.Now().Add(10 * time.Second)
	for time.Now().Before(until) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("composed network condition timed out")
}
func startNode(t *testing.T, p *composed.WorkProtocol, path string) *composedNode {
	t.Helper()
	return startNodeWith(t, p, path, mempool.MemoryConfig{MaxTransactions: 100, MaxBytes: 2 << 20}, true)
}

// startNodeWith selects the pool configuration; stateless omits the ledger
// dependency, as a node without stateful admission would.
func startNodeWith(t *testing.T, p *composed.WorkProtocol, path string, poolConfig mempool.MemoryConfig, stateful bool) *composedNode {
	t.Helper()
	sd := storage.KVDeps{Backend: testbackend.Bolt(t, filepath.Join(path, "chain.db")), Protocol: p}
	var archive *transactions.Archive
	var local *materializer.Materializer
	if p.RequiresMaterialization() {
		var e error
		archive, e = transactions.New(transactions.Config{}, transactions.Deps{Protocol: p, Backend: testbackend.Bolt(t, filepath.Join(path, "archive.db"))})
		if e != nil {
			t.Fatal(e)
		}
		local, e = materializer.New(materializer.Config{}, materializer.Deps{Protocol: p, References: p, Sources: []bodycap.TransactionSource{archive}})
		if e != nil {
			t.Fatal(e)
		}
		sd.Archive = archive
		sd.Materializer = local
	}
	s, e := storage.NewKV(storage.KVConfig{}, sd)
	if e != nil {
		t.Fatal(e)
	}
	poolDeps := mempool.Deps{Protocol: p}
	if stateful {
		poolDeps.Ledger = s
	}
	pool, e := mempool.NewMemory(poolConfig, poolDeps)
	if e != nil {
		t.Fatal(e)
	}
	executor, e := composed.NewExecutor(p, s)
	if e != nil {
		t.Fatal(e)
	}
	selector, e := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	builder, e := builder.NewBasic(builder.BasicConfig{MaxTransactionBytes: 1 << 20}, builder.Deps{Protocol: p, Ledger: s, Pool: pool, Executor: executor, Selector: selector})
	if e != nil {
		t.Fatal(e)
	}
	network, e := network.NewLibp2p(network.Config{Listen: []string{"/ip4/127.0.0.1/tcp/0"}, Timeout: "3s"}, network.Deps{Protocol: p, Identity: newPeerIdentity()})
	if e != nil {
		t.Fatal(e)
	}
	host, e := runtime.NewCoordinator(runtime.CoordinatorDeps{Protocol: p, Ledger: s, Pool: pool, Builder: builder, Executor: executor})
	if e != nil {
		t.Fatal(e)
	}
	router := routertest.Start(t, network)
	resources := []core.Lifecycle{network}
	var fetch bodycap.Materializer
	if archive != nil {
		source, e := remote.New(remote.Config{}, remote.Deps{Protocol: p, Network: network, Router: router})
		if e != nil {
			t.Fatal(e)
		}
		fetch, e = materializer.New(materializer.Config{}, materializer.Deps{Protocol: p, References: p, Sources: []bodycap.TransactionSource{archive, source}})
		if e != nil {
			t.Fatal(e)
		}
		server, e := remote.NewServer(remote.Config{}, remote.ServerDeps{Protocol: p, Source: archive, Router: router})
		if e != nil {
			t.Fatal(e)
		}
		resources = []core.Lifecycle{archive, s, network, server}
	}
	mining := false
	imp, e := replication.NewImporter(replication.ImportConfig{}, replication.ImportDeps{Rules: p, Ledger: s, Executor: executor, Pool: pool, Materializer: fetch})
	if e != nil {
		t.Fatal(e)
	}
	rep, e := replication.NewSync(replication.SyncConfig{Interval: "20ms"}, replication.SyncDeps{Rules: p, Ledger: s, Pool: pool, Router: router, Network: network, Importer: imp})
	if e != nil {
		t.Fatal(e)
	}
	consensus, e := consensus.NewPoW(consensus.PoWConfig{Interval: "20ms", Mining: &mining}, consensus.PoWDeps{Protocol: p, Ledger: s, Builder: builder, Importer: imp, Replication: rep})
	if e != nil {
		t.Fatal(e)
	}
	runner, e := runtime.NewRunner(runtime.RunnerConfig{ShutdownTimeout: "5s"}, runtime.RunnerDeps{Ledger: s, Host: host, Consensus: consensus, Resources: resources})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n := &composedNode{s, pool, builder, network, cancel, make(chan error, 1)}
	go func() { n.done <- runner.Run(ctx) }()
	eventually(t, func() bool { return len(network.Addresses()) > 0 })
	t.Cleanup(func() { n.stop(t) })
	return n
}
func (n *composedNode) stop(t *testing.T) {
	t.Helper()
	if n.cancel == nil {
		return
	}
	n.cancel()
	select {
	case e := <-n.done:
		if e != nil {
			t.Errorf("composed shutdown: %v", e)
		}
	case <-time.After(6 * time.Second):
		t.Error("composed shutdown timed out")
	}
	n.cancel = nil
}
func TestComposedAccountUTXORealNetworkAndRestart(t *testing.T) {
	for _, kind := range []string{"account", "utxo", "counter"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{6}, 32))
			owner := asset.AddressOf(key[32:])
			to := assetcap.Address{7}
			miner := assetcap.Address{8}
			var engine model.Engine
			var tx core.Transaction
			if kind == "account" {
				engine = accountEngine(t, "real-"+kind, assetcap.Allocation{Address: owner, Amount: assetcap.Units(100)})
			} else if kind == "utxo" {
				m, _ := utxo.New(utxo.Config{Network: "real-" + kind, Allocations: []assetcap.Allocation{{Address: owner, Amount: assetcap.Units(100)}}})
				engine = m
				raw := utxo.Transaction{Network: "real-" + kind, Inputs: []utxo.Input{{Previous: m.GenesisOutpoints()[0]}}, Outputs: []utxo.Output{{To: to, Amount: 30}, {To: owner, Amount: 68}}}
				if e := raw.Sign(t.Context(), signertest.Local(key)); e != nil {
					t.Fatal(e)
				}
				tx, _ = utxo.Wrap(raw)
			} else {
				engine = identityCounter{counterModel{testprotocol.New("real-" + kind)}}
				tx = testprotocol.Tx{Label: "increment"}
			}
			reward := uint64(50)
			if kind == "counter" {
				reward = 0
			}
			rule, _ := pow.New(pow.Config{RetargetInterval: 100, TargetSpacing: 10, InitialReward: assetcap.Units(reward)})
			p, e := composed.NewPoW(composed.Config{Network: "real-" + kind, GenesisTime: 1700000000, Producer: miner[:]}, engine, rule, rule)
			if e != nil {
				t.Fatal(e)
			}
			if m, ok := engine.(*account.Engine); ok {
				tx = accountTx(t, m, key, account.Transaction{Nonce: 1, MaxFee: assetcap.Units(2), Call: account.TransferCall(to, assetcap.Units(30))})
			}
			root := t.TempDir()
			nodes := []*composedNode{startNode(t, p, filepath.Join(root, "0")), startNode(t, p, filepath.Join(root, "1"))}
			connect := func() {
				if e := nodes[0].network.Connect(ctx, nodes[1].network.Addresses()[0]); e != nil {
					t.Fatal(e)
				}
			}
			connect()
			if e = nodes[0].pool.Add(ctx, tx); e != nil {
				t.Fatal(e)
			}
			eventually(t, func() bool { txs, _ := nodes[1].pool.Candidates(ctx); return len(txs) == 1 })
			mine := func(n *composedNode) {
				parent, _ := n.ledger.Head(ctx)
				b, r, e := n.builder.Build(ctx, parent)
				if e != nil {
					t.Fatal(e)
				}
				b, e = p.Seal(ctx, b)
				if e != nil {
					t.Fatal(e)
				}
				r.BlockID = b.ID()
				if _, e = n.ledger.Import(ctx, parent, b, r); e != nil {
					t.Fatal(e)
				}
				txs, _ := p.Transactions(b)
				ids := make([]core.ID, len(txs))
				for i, tx := range txs {
					ids[i] = tx.ID()
				}
				if e = n.pool.Remove(ctx, ids); e != nil {
					t.Fatal(e)
				}
			}
			mine(nodes[1])
			eventually(t, func() bool { _, e := nodes[0].ledger.Transaction(ctx, tx.ID()); return e == nil })
			nodes[0].stop(t)
			mine(nodes[1])
			mine(nodes[1])
			nodes[0] = startNode(t, p, filepath.Join(root, "0"))
			connect()
			eventually(t, func() bool { a, _ := nodes[0].ledger.Head(ctx); b, _ := nodes[1].ledger.Head(ctx); return a == b })
			var entries map[string][]byte
			var rootHash core.Commitment
			for i, n := range nodes {
				head, _ := n.ledger.Head(ctx)
				snap, e := n.ledger.Snapshot(ctx, head)
				if e != nil {
					t.Fatal(e)
				}
				state, _ := core.ReadState(ctx, snap)
				if i == 0 {
					entries = state
					rootHash = snap.Root()
				} else if rootHash != snap.Root() || !reflect.DeepEqual(entries, state) {
					t.Fatal("network state divergence")
				}
				snap.Close()
				if _, e = n.ledger.Transaction(ctx, tx.ID()); e != nil {
					t.Fatal(fmt.Errorf("confirmed tx lost: %w", e))
				}
			}
		})
	}
}

func newPeerIdentity() *identity.Provider {
	p, _ := identity.New(identity.Config{KeyID: "p2p"}, identity.Deps{Store: keystore.NewMemory()})
	return p
}

func TestReferenceNetworkFetchWithoutPoolAndOfflineReopen(t *testing.T) {
	ctx := context.Background()
	engine := identityCounter{counterModel{testprotocol.New("reference-network")}}
	rule, _ := pow.New(pow.Config{})
	p, e := composed.NewPoW(composed.Config{Network: "reference-network", GenesisTime: 1700000000, ReferenceBody: true}, engine, rule, rule)
	if e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	a := startNode(t, p, filepath.Join(root, "a"))
	b := startNode(t, p, filepath.Join(root, "b"))
	tx := testprotocol.Tx{Label: "increment"}
	if e = a.pool.Add(ctx, tx); e != nil {
		t.Fatal(e)
	}
	head, _ := a.ledger.Head(ctx)
	block, r, e := a.builder.Build(ctx, head)
	if e != nil {
		t.Fatal(e)
	}
	block, e = p.Seal(ctx, block)
	if e != nil {
		t.Fatal(e)
	}
	r.BlockID = block.ID()
	if _, e = a.ledger.Import(ctx, head, block, r); e != nil {
		t.Fatal(e)
	}
	a.pool.Remove(ctx, []core.ID{tx.ID()})
	if e = a.network.Connect(ctx, b.network.Addresses()[0]); e != nil {
		t.Fatal(e)
	}
	eventually(t, func() bool { h, _ := b.ledger.Head(ctx); return h == block.ID() })
	a.stop(t)
	b.stop(t)
	b = startNode(t, p, filepath.Join(root, "b"))
	got, e := b.ledger.Block(ctx, block.ID())
	if e != nil {
		t.Fatal(e)
	}
	txs, e := p.Transactions(got)
	if e != nil || len(txs) != 1 || txs[0].ID() != tx.ID() {
		t.Fatal(txs, e)
	}
}
