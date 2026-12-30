package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/api"
	apihttp "github.com/lengzhao/GoChainKit/api/http"
	accountapi "github.com/lengzhao/GoChainKit/api/http/account"
	builder "github.com/lengzhao/GoChainKit/builder"
	selector "github.com/lengzhao/GoChainKit/builder/selector"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/asset"
	consensus "github.com/lengzhao/GoChainKit/consensus"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	custody "github.com/lengzhao/GoChainKit/keystore/signer"
	pool "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/model/account"
	network "github.com/lengzhao/GoChainKit/network"
	runtime "github.com/lengzhao/GoChainKit/node"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	choice "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	poa "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	seal "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	static "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	replication "github.com/lengzhao/GoChainKit/replication"
	store "github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/tests/routertest"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
)

const authorityGenesis int64 = 1000000000

type authorityNode struct {
	ledger   *store.KVStore
	protocol *composed.Protocol
	network  *network.Transport
	api      *apihttp.Server
	voter    *poa.Voter
	choice   *poa.Choice
	sealer   *poa.Sealer // nil without a producer
	cancel   context.CancelFunc
	done     chan struct{}
	err      error // published by close(done)
}

func authorityWait(t *testing.T, nodes []*authorityNode, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		for i, n := range nodes {
			select {
			case <-n.done:
				t.Fatalf("authority node %d exited: %v", i, n.err)
			default:
			}
		}
		if check() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("authority network condition timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
func (n *authorityNode) stop(t *testing.T) {
	t.Helper()
	if n.cancel == nil {
		return
	}
	n.cancel()
	select {
	case <-n.done:
		if n.err != nil {
			t.Errorf("authority shutdown: %v", n.err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("authority shutdown timeout")
	}
	n.cancel = nil
}
func startAuthorityNode(t *testing.T, path string, producer int, clock func() time.Time, keys []ed25519.PrivateKey, owner assetcap.Address) *authorityNode {
	t.Helper()
	return startAuthority(t, path, producer, clock, keys, authorityModel(t, owner), false)
}

func authorityModel(t *testing.T, owner assetcap.Address) *account.Engine {
	return accountEngine(t, "authority-network", assetcap.Allocation{Address: owner, Amount: assetcap.Units(100)})
}

// startPoANode runs one PoA member over model; the chain network is the model's.
func startPoANode(t *testing.T, path string, producer int, clock func() time.Time, keys []ed25519.PrivateKey, model *account.Engine) *authorityNode {
	t.Helper()
	return startAuthority(t, path, producer, clock, keys, model, false)
}

// startAuthority optionally runs a finality voter (with persisted vote lock
// and sealer slot record under path) sharing the sync router.
func startAuthority(t *testing.T, path string, producer int, clock func() time.Time, keys []ed25519.PrivateKey, model *account.Engine, vote bool) *authorityNode {
	t.Helper()
	ctx := context.Background()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	members := make([]valcap.Member, len(keys))
	for i, k := range keys {
		members[i] = valcap.Member{ID: core.ID(fmt.Sprintf("member-%d", i)), Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: k[32:]}}
	}
	roster, e := static.NewMembers(static.MembersConfig{Members: members})
	must(e)
	rule, e := poa.New(poa.Config{GenesisTime: authorityGenesis, SlotSeconds: 1}, poa.Deps{Members: roster, Verifier: &suite.Verifier{}})
	must(e)
	var id []byte
	if producer >= 0 {
		id = []byte(members[producer].ID)
	}
	branch, e := choice.NewChoice(choice.ChoiceConfig{}, choice.ChoiceDeps{Members: roster, Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	p, e := composed.New(composed.Config{Network: model.Protocol().Network, GenesisTime: authorityGenesis, Producer: id, Clock: clock, StateCommitment: "state-tree/v1"}, model, rule, branch)
	must(e)
	s, e := store.NewKV(store.KVConfig{}, store.KVDeps{Backend: testbackend.Bolt(t, filepath.Join(path, "chain.db")), Protocol: p})
	must(e)
	m, e := pool.NewMemory(pool.MemoryConfig{MaxTransactions: 100, MaxBytes: 4 << 20}, pool.Deps{Protocol: p})
	must(e)
	ex, e := composed.NewExecutor(p, s)
	must(e)
	sel, e := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: p})
	must(e)
	b, e := builder.NewBasic(builder.BasicConfig{MaxTransactionBytes: 1 << 20}, builder.Deps{Protocol: p, Ledger: s, Pool: m, Executor: ex, Selector: sel})
	must(e)
	n, e := network.NewLibp2p(network.Config{Listen: []string{"/ip4/127.0.0.1/tcp/0"}, Timeout: "3s"}, network.Deps{Protocol: p, Identity: newPeerIdentity()})
	must(e)
	host, e := runtime.NewCoordinator(runtime.CoordinatorDeps{Protocol: p, Ledger: s, Builder: b, Executor: ex, Pool: m})
	must(e)
	imp, e := replication.NewImporter(replication.ImportConfig{}, replication.ImportDeps{Rules: p, Ledger: s, Executor: ex, Pool: m})
	must(e)
	router := routertest.Start(t, n)
	rep, e := replication.NewSync(replication.SyncConfig{Interval: "10ms"}, replication.SyncDeps{Rules: p, Ledger: s, Pool: m, Router: router, Network: n, Importer: imp})
	must(e)
	var signing consensus.AuthorityProducer
	var workers []runtime.Worker
	var voterSigner signcap.Signer
	if producer >= 0 {
		secret := keystore.NewMemory()
		must(secret.Create(ctx, "authority", keys[producer]))
		signer, e := custody.New(custody.Config{KeyID: "authority"}, custody.Deps{Store: secret})
		must(e)
		slotFile := ""
		if vote {
			slotFile = filepath.Join(path, "sealer-slot.json")
		}
		signing, e = seal.NewSealer(seal.SealerConfig{Clock: clock, SlotFile: slotFile}, seal.SealerDeps{Rule: rule, Signer: signer})
		must(e)
		voterSigner = signer
	}
	var voter *poa.Voter
	if vote {
		voter, e = poa.NewVoter(poa.VoterConfig{LockFile: filepath.Join(path, "vote-lock.json"), Interval: "5ms", Rebroadcast: "100ms", Clock: clock}, poa.VoterDeps{Choice: branch, Ledger: s, Router: router, Signer: voterSigner, Rules: rule, Inputs: p})
		must(e)
		workers = append(workers, voter)
	}
	c, e := consensus.NewAuthority(consensus.AuthorityConfig{Interval: "5ms"}, consensus.AuthorityDeps{Protocol: p, Ledger: s, Builder: b, Importer: imp, Replication: rep, Producer: signing})
	must(e)
	query, e := api.New(api.Config{}, api.Deps{Protocol: p, Ledger: s, Pool: m})
	must(e)
	routes, e := accountapi.New(accountapi.Config{}, accountapi.Deps{Protocol: p, Query: query})
	must(e)
	http, e := apihttp.New(apihttp.Config{Listen: "127.0.0.1:0"}, apihttp.Deps{Query: query, Network: n, Modules: []httpcap.RouteProvider{routes}})
	must(e)
	runner, e := runtime.NewRunner(runtime.RunnerConfig{ShutdownTimeout: "5s"}, runtime.RunnerDeps{Ledger: s, Host: host, Consensus: c, Resources: []core.Lifecycle{n, http}, Workers: append(workers, http)})
	must(e)
	run, cancel := context.WithCancel(ctx)
	out := &authorityNode{ledger: s, protocol: p, network: n, api: http, voter: voter, choice: branch, cancel: cancel, done: make(chan struct{})}
	if sl, ok := signing.(*poa.Sealer); ok {
		out.sealer = sl
	}
	// The listener can already have an address while the recovery gate
	// still serves 503. Wait for the runner's post-recovery notification.
	readyRunner, ok := runner.(interface {
		RunReady(context.Context, func(bool)) error
	})
	if !ok {
		cancel()
		t.Fatal("authority runner lacks startup notification")
	}
	var ready atomic.Bool
	go func() { out.err = readyRunner.RunReady(run, ready.Store); close(out.done) }()
	t.Cleanup(func() { out.stop(t) })
	authorityWait(t, []*authorityNode{out}, func() bool { return ready.Load() && len(n.Addresses()) > 0 && len(http.Addresses()) > 0 })
	return out
}

func TestAuthorityThreeNodesHTTPForkAndObserverRecovery(t *testing.T) {
	ctx := context.Background()
	var now atomic.Int64
	now.Store(authorityGenesis)
	clock := func() time.Time { return time.Unix(now.Load(), 0) }
	keys := make([]ed25519.PrivateKey, 3)
	for i := range keys {
		seed := make([]byte, 32)
		seed[0] = byte(i + 1)
		keys[i] = ed25519.NewKeyFromSeed(seed)
	}
	sender := ed25519.NewKeyFromSeed(make([]byte, 32))
	owner := asset.AddressOf(sender[32:])
	recipient := assetcap.Address{9}
	dir := t.TempDir()
	nodes := make([]*authorityNode, 3)
	for i := range nodes {
		nodes[i] = startAuthorityNode(t, filepath.Join(dir, fmt.Sprint(i)), i, clock, keys, owner)
	}
	head := func(n *authorityNode) core.ID {
		h, e := n.ledger.Head(ctx)
		if e != nil {
			t.Fatal(e)
		}
		return h
	}
	genesis := head(nodes[0])
	tx := accountTx(t, nodes[0].protocol.ExecutionModel().(*account.Engine), sender, account.Transaction{MaxFee: assetcap.Units(1), Nonce: 1, Call: account.TransferCall(recipient, assetcap.Units(7))})
	wire, e := nodes[0].protocol.EncodeTransaction(tx)
	if e != nil {
		t.Fatal(e)
	}
	id := apihttp.Hex(tx.ID())
	apiCall(t, nodes[0].api.Addresses()[0]+"/v1/transactions", "POST", map[string]any{"data": wire}, 202)
	// Disconnected, only member-0 may produce height 1. The others never
	// skip to a later height of their own: every height needs its block.
	now.Store(authorityGenesis + 3)
	authorityWait(t, nodes, func() bool { return head(nodes[0]) != genesis })
	first := head(nodes[0])
	time.Sleep(100 * time.Millisecond)
	if head(nodes[1]) != genesis || head(nodes[2]) != genesis {
		t.Fatal("a validator skipped height 1 of an absent proposer")
	}
	if b, e := nodes[0].ledger.Block(ctx, first); e != nil {
		t.Fatal(e)
	} else if v, e := composed.Unwrap(b); e != nil || v.Header.Height != 1 || v.Header.Timestamp != authorityGenesis+1 || string(v.Header.Producer) != "member-0" || len(v.Proof) != ed25519.SignatureSize {
		t.Fatalf("invalid height 1 block: %+v, %v", v.Header, e)
	}
	for i := 1; i < 3; i++ {
		if e := nodes[i].network.Connect(ctx, nodes[0].network.Addresses()[0]); e != nil {
			t.Fatal(e)
		}
	}
	// Connected, members 1 and 2 catch up heights 2 and 3 at once, each
	// stamped with its own slot time.
	authorityWait(t, nodes, func() bool {
		for _, n := range nodes {
			h := head(n)
			b, e := n.ledger.Block(ctx, h)
			if e != nil {
				return false
			}
			v, e := composed.Unwrap(b)
			if e != nil || v.Header.Height < 3 {
				return false
			}
			if _, e = n.ledger.Transaction(ctx, tx.ID()); e != nil {
				return false
			}
		}
		return head(nodes[0]) == head(nodes[1]) && head(nodes[1]) == head(nodes[2])
	})
	target := head(nodes[0])
	if b, e := nodes[0].ledger.Block(ctx, target); e != nil {
		t.Fatal(e)
	} else if v, e := composed.Unwrap(b); e != nil || v.Header.Height != 3 || v.Header.Timestamp != authorityGenesis+3 || string(v.Header.Producer) != "member-2" {
		t.Fatalf("unexpected height 3 head: %+v, %v", v.Header, e)
	}
	var expectedRoot core.Commitment
	assertState := func(n *authorityNode) {
		t.Helper()
		s, e := n.ledger.Snapshot(ctx, target)
		if e != nil {
			t.Fatal(e)
		}
		defer s.Close()
		a, e := account.Balance(ctx, s, owner)
		if e != nil || a != assetcap.Units(92) {
			t.Fatalf("sender balance %d: %v", a, e)
		}
		a, e = account.Balance(ctx, s, recipient)
		if e != nil || a != assetcap.Units(7) {
			t.Fatalf("recipient balance %d: %v", a, e)
		}
		b, e := n.ledger.Block(ctx, target)
		if e != nil {
			t.Fatal(e)
		}
		v, e := composed.Unwrap(b)
		if e != nil || len(v.Proof) != ed25519.SignatureSize {
			t.Fatalf("signed head: %v", e)
		}
		if !bytes.Equal([]byte(s.Root()), v.Header.StateRoot) {
			t.Fatal("snapshot root differs from signed header")
		}
		if expectedRoot == "" {
			expectedRoot = s.Root()
		} else if s.Root() != expectedRoot {
			t.Fatal("state roots differ across nodes/reopen")
		}
	}
	for _, n := range nodes {
		assertState(n)
	}
	assertAPI := func(n *authorityNode) {
		t.Helper()
		confirmation := apiCall(t, n.api.Addresses()[0]+"/v1/transactions/"+id, "GET", nil, 200)
		if confirmation["status"] != "confirmed" || confirmation["id"] != id {
			t.Fatal("transaction not confirmed", confirmation)
		}
		receipt := apiCall(t, n.api.Addresses()[0]+"/v1/receipts/"+id, "GET", nil, 200)
		if receipt["id"] != id || receipt["blockId"] != confirmation["blockId"] || receipt["index"] != confirmation["index"] {
			t.Fatal("receipt confirmation mismatch", receipt, confirmation)
		}
		balance := apiCall(t, n.api.Addresses()[0]+"/v1/accounts/"+hex.EncodeToString(recipient[:]), "GET", nil, 200)
		if balance["balance"] != "7" || balance["at"] != apihttp.Hex(target) {
			t.Fatal("unanchored/wrong balance", balance)
		}
	}
	for _, n := range nodes {
		assertAPI(n)
	}
	nodes[2].stop(t)
	now.Store(authorityGenesis + 7)
	height := func(id core.ID) uint64 {
		b, e := nodes[0].ledger.Block(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		v, _ := composed.Unwrap(b)
		return v.Header.Height
	}
	authorityWait(t, nodes[:2], func() bool { return height(head(nodes[0])) == 5 && head(nodes[0]) == head(nodes[1]) })
	target = head(nodes[0])
	// Height 6 belongs to the absent member-2. Without a timeout certificate
	// (no quorum, no voters) nobody skips it.
	time.Sleep(100 * time.Millisecond)
	if head(nodes[0]) != target || head(nodes[1]) != target {
		t.Fatal("height of an absent proposer skipped")
	}
	nodes[2] = startAuthorityNode(t, filepath.Join(dir, "2"), -1, clock, keys, owner)
	if e := nodes[2].network.Connect(ctx, nodes[0].network.Addresses()[0]); e != nil {
		t.Fatal(e)
	}
	authorityWait(t, nodes, func() bool { return head(nodes[2]) == target })
	for _, n := range nodes {
		assertState(n)
		n.stop(t)
	}
	for i := range nodes {
		nodes[i] = startAuthorityNode(t, filepath.Join(dir, fmt.Sprint(i)), -1, clock, keys, owner)
		if head(nodes[i]) != target {
			t.Fatal("reopened canonical head changed")
		}
		assertState(nodes[i])
		assertAPI(nodes[i])
	}
}
