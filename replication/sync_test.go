package replication

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	messagecap "github.com/lengzhao/GoChainKit/cap/message"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	pow "github.com/lengzhao/GoChainKit/protocol/powkv"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

func TestPoWWirePreservesBinaryID(t *testing.T) {
	want := []byte{0xff, 0, 0x80}
	b, err := wirecodec.Marshal(syncMessage{Cursor: want})
	if err != nil {
		t.Fatal(err)
	}
	var got syncMessage
	if err = wirecodec.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if string(got.Cursor) != string(want) {
		t.Fatal("binary ID changed")
	}
}

type powTestProtocol struct{ consensuscap.WorkProtocol }

func (powTestProtocol) Protocol() core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: "test", Version: "1", Network: "test"}
}
func (powTestProtocol) Parent(b core.Block) (core.ID, error) {
	if b.ID() == "genesis" {
		return "", nil
	}
	return "genesis", nil
}
func (powTestProtocol) EncodeBlock(b core.Block) ([]byte, error) { return []byte(b.ID()), nil }

type powTestLedger struct{ chaincap.BranchLedger }

func (powTestLedger) Head(context.Context) (core.ID, error) { return "tip", nil }
func (powTestLedger) Block(_ context.Context, id core.ID) (core.Block, error) {
	return powTestBlock(id), nil
}

type powTestBlock core.ID

func (b powTestBlock) ID() core.ID { return core.ID(b) }

type powTestPool struct{ core.Mempool }

func (powTestPool) Candidates(context.Context) ([]core.Transaction, error) { return nil, nil }
func TestPoWHandlerDescriptorAndSideCursorFallback(t *testing.T) {
	p := &chainSync{SyncDeps: SyncDeps{Rules: powTestProtocol{}, Ledger: powTestLedger{}, Pool: powTestPool{}}}
	raw, _ := wirecodec.Marshal(syncMessage{})
	if _, e := p.handle(context.Background(), "test-peer", raw); e == nil {
		t.Fatal("accepted wrong descriptor")
	}
	raw, _ = wirecodec.Marshal(syncMessage{Descriptor: p.Rules.Protocol(), Cursor: []byte("side-tip"), Locator: [][]byte{[]byte("genesis")}})
	out, e := p.handle(context.Background(), "test-peer", raw)
	if e != nil {
		t.Fatal(e)
	}
	var response syncMessage
	if e = wirecodec.Unmarshal(out, &response); e != nil {
		t.Fatal(e)
	}
	if len(response.Blocks) != 1 || string(response.Blocks[0]) != "tip" {
		t.Fatalf("side cursor did not fall back to canonical locator: %+v", response)
	}
}

type listPoWPool struct {
	core.Mempool
	txs []core.Transaction
}

func (p listPoWPool) Candidates(context.Context) ([]core.Transaction, error) { return p.txs, nil }
func TestPoWLargeTransactionBudgetAndRotation(t *testing.T) {
	p, _ := pow.New(pow.Config{ChainID: "large"})
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	large := pow.Transaction{ChainID: "large", Nonce: 1, Key: []byte("large"), Value: make([]byte, 1<<20)}
	large.Sign(t.Context(), signertest.Local(key))
	bigTx, _ := pow.WrapTransaction(large)
	small := pow.Transaction{ChainID: "large", Nonce: 2, Key: []byte("small"), Value: []byte("v")}
	small.Sign(t.Context(), signertest.Local(key))
	smallTx, _ := pow.WrapTransaction(small)
	c := &chainSync{SyncDeps: SyncDeps{Rules: p, Pool: listPoWPool{txs: []core.Transaction{bigTx, smallTx}}}}
	all, e := c.pendingBytes(context.Background(), "a", 2<<20)
	if e != nil || len(all) != 2 {
		t.Fatal("maximal legal transaction omitted", e)
	}
	limited, e := c.pendingBytes(context.Background(), "b", 1024)
	if e != nil || len(limited) != 1 {
		t.Fatal("oversized candidate blocked later small transaction", e)
	}
	if string(limited[0]) == string(all[0]) {
		t.Fatal("did not skip large item")
	}
}

// executablePoWPool holds one executable and one deferred entry.
type executablePoWPool struct {
	listPoWPool
	executable []core.Transaction
}

func (p executablePoWPool) Executable(context.Context) ([]core.Transaction, error) {
	return p.executable, nil
}
func TestPendingPropagatesOnlyExecutable(t *testing.T) {
	p, _ := pow.New(pow.Config{ChainID: "gossip"})
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	wrap := func(nonce uint64) core.Transaction {
		tx := pow.Transaction{ChainID: "gossip", Nonce: nonce, Key: []byte("k"), Value: []byte("v")}
		tx.Sign(t.Context(), signertest.Local(key))
		out, _ := pow.WrapTransaction(tx)
		return out
	}
	ready, waiting := wrap(1), wrap(9)
	want, _ := p.EncodeTransaction(ready)
	c := &chainSync{SyncDeps: SyncDeps{Rules: p, Pool: executablePoWPool{listPoWPool{txs: []core.Transaction{ready, waiting}}, []core.Transaction{ready}}}}
	for _, peer := range []string{"a", "b"} {
		out, e := c.pendingBytes(context.Background(), peer, 2<<20)
		if e != nil || len(out) != 1 || string(out[0]) != string(want) {
			t.Fatal("deferred entry propagated", len(out), e)
		}
	}
	// Pools without the capability keep propagating all candidates.
	c = &chainSync{SyncDeps: SyncDeps{Rules: p, Pool: listPoWPool{txs: []core.Transaction{ready, waiting}}}}
	if out, e := c.pendingBytes(context.Background(), "a", 2<<20); e != nil || len(out) != 2 {
		t.Fatal("fallback to candidates", len(out), e)
	}
}

// Each pooled transaction crosses each link once; a peer that disconnected
// for a round, or a transaction that left and re-entered the pool, is offered again.
func TestPendingSendsEachTransactionOncePerPeer(t *testing.T) {
	p, _ := pow.New(pow.Config{ChainID: "once"})
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	wrap := func(nonce uint64) core.Transaction {
		tx := pow.Transaction{ChainID: "once", Nonce: nonce, Key: []byte("k"), Value: []byte("v")}
		tx.Sign(t.Context(), signertest.Local(key))
		out, _ := pow.WrapTransaction(tx)
		return out
	}
	first, second := wrap(1), wrap(2)
	pool := &listPoWPool{txs: []core.Transaction{first}}
	c := &chainSync{SyncDeps: SyncDeps{Rules: p, Pool: pool}}
	ctx := context.Background()
	count := func(peer string) int {
		t.Helper()
		c.mu.Lock()
		defer c.mu.Unlock()
		out, e := c.pendingBytes(ctx, peer, 2<<20)
		if e != nil {
			t.Fatal(e)
		}
		return len(out)
	}
	if count("a") != 1 || count("a") != 0 || count("b") != 1 {
		t.Fatal("first transaction not sent exactly once per peer")
	}
	pool.txs = append(pool.txs, second)
	if count("a") != 1 || count("a") != 0 {
		t.Fatal("new transaction not sent exactly once")
	}
	// Received from c: never echoed back to it.
	c.mu.Lock()
	c.known.mark("c", first.ID())
	c.mu.Unlock()
	if count("c") != 1 {
		t.Fatal("echoed a transaction to the peer it came from")
	}
	// Left the pool: forgotten, so a later re-entry is offered again.
	pool.txs = []core.Transaction{second}
	count("a")
	pool.txs = []core.Transaction{first, second}
	if count("a") != 1 {
		t.Fatal("re-entered transaction not offered")
	}
	// Still pooled after ResendAfter: offered again (the peer may have dropped it).
	c.mu.Lock()
	c.known.peers["a"][second.ID()] = time.Now().Add(-ResendAfter)
	c.mu.Unlock()
	if count("a") != 1 || count("a") != 0 {
		t.Fatal("stale transaction not resent exactly once")
	}
	// Disconnected for a round: served afresh.
	c.known.forgetPeers([]string{"b"})
	if count("a") != 2 || count("b") != 1 { // b still knows first; only second is new to it
		t.Fatal("peer state not reset on disconnect")
	}
}

type failingPoWLedger struct {
	chaincap.BranchLedger
	err error
}

func (s failingPoWLedger) Head(context.Context) (core.ID, error) { return "", s.err }
func TestPoWSyncLocalFailureTyped(t *testing.T) {
	failure := errors.New("disk unavailable")
	p := &chainSync{SyncDeps: SyncDeps{Rules: powTestProtocol{}, Ledger: failingPoWLedger{err: failure}, Pool: powTestPool{}}}
	_, e := p.syncPeer(context.Background(), "peer", nil)
	var local *replicationcap.LocalServiceError
	if !errors.As(e, &local) || !errors.Is(e, failure) {
		t.Fatal("storage failure treated as remote error", e)
	}
}

type canceledPoWLedger struct{ chaincap.BranchLedger }

func (canceledPoWLedger) Head(ctx context.Context) (core.ID, error) { return "", ctx.Err() }
func TestPoWHandlerRequestCancellationNotFatal(t *testing.T) {
	p := &chainSync{SyncDeps: SyncDeps{Rules: powTestProtocol{}, Ledger: canceledPoWLedger{}, Pool: powTestPool{}}, fatal: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw, _ := wirecodec.Marshal(p.message())
	_, e := p.handle(ctx, "test-peer", raw)
	if !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	select {
	case e := <-p.fatal:
		t.Fatal("request cancellation stopped node", e)
	default:
	}
	if pureCancellation(errors.Join(context.Canceled, errors.New("disk failed"))) {
		t.Fatal("mixed error lost")
	}
	if pureCancellation(&core.CommittedError{Cause: context.Canceled}) {
		t.Fatal("committed failure lost")
	}
}

// Shutdown must join in-flight handlers so a local failure cannot disappear
// merely because the root cancellation raced it.
type handlerNetwork struct {
	networkcap.Network
	installed chan networkcap.Handler
}

func (n handlerNetwork) Handle(h networkcap.Handler) error {
	n.installed <- h
	return nil
}
func (handlerNetwork) Peers() []string { return nil }

type barrierHeadLedger struct {
	chaincap.BranchLedger
	entered, release chan struct{}
	failure          error
}

func (l barrierHeadLedger) Head(context.Context) (core.ID, error) {
	close(l.entered)
	<-l.release
	return "", l.failure
}
func TestSyncShutdownJoinsHandlerLocalFailure(t *testing.T) {
	failure := errors.New("local read failed while stopping")
	entered, release := make(chan struct{}), make(chan struct{})
	network := handlerNetwork{installed: make(chan networkcap.Handler, 1)}
	p := &chainSync{SyncDeps: SyncDeps{Rules: powTestProtocol{}, Ledger: barrierHeadLedger{entered: entered, release: release, failure: failure}, Pool: powTestPool{}, Network: network, Router: directRouter{network}}, interval: time.Hour, fatal: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	handler := <-network.installed
	raw, _ := wirecodec.Marshal(p.message())
	handled := make(chan struct{})
	go func() { defer close(handled); handler(context.Background(), "peer", raw) }()
	<-entered
	cancel()
	select {
	case e := <-done:
		close(release)
		<-handled
		t.Fatalf("Run returned before handler completed: %v", e)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	<-handled
	if e := <-done; !errors.Is(e, failure) {
		t.Fatalf("handler failure lost: %v", e)
	}
	if _, e := handler(context.Background(), "peer", raw); !errors.Is(e, core.ErrClosed) {
		t.Fatalf("stopped handler accepted work: %v", e)
	}
	if e := p.Run(context.Background()); !errors.Is(e, core.ErrClosed) {
		t.Fatalf("service accepted second Run: %v", e)
	}
}

type admissionLedger struct {
	chaincap.BranchLedger
	failure error
}

func (l admissionLedger) Transaction(context.Context, core.ID) (core.ConfirmedTransaction, error) {
	return core.ConfirmedTransaction{}, l.failure
}
func TestSyncAdmissionMixedExpectedErrorIsLocal(t *testing.T) {
	failure := errors.New("local admission failed")
	for _, test := range []struct{ lookup, add error }{
		{lookup: errors.Join(core.ErrNotFound, failure)},
		{lookup: core.ErrNotFound, add: errors.Join(core.ErrFull, failure)},
		{lookup: core.ErrNotFound, add: errors.Join(core.ErrInvalidTransaction, failure)},
	} {
		p := &chainSync{SyncDeps: SyncDeps{Ledger: admissionLedger{failure: test.lookup}, Pool: failingAddPool{failure: test.add}}}
		err := p.admit(context.Background(), powTestBlock("tx"))
		var local *replicationcap.LocalServiceError
		if !errors.As(err, &local) || !errors.Is(err, failure) {
			t.Fatalf("admission fault hidden by expected error: %v", err)
		}
	}
}

type importPageProtocol struct{ powTestProtocol }

func (importPageProtocol) DecodeBlock(data []byte) (core.Block, error) {
	return powTestBlock(core.ID(data)), nil
}

type importPageNetwork struct{ networkcap.Network }

func (importPageNetwork) Request(context.Context, string, []byte) ([]byte, error) {
	return wirecodec.Marshal(syncMessage{Descriptor: powTestProtocol{}.Protocol(), Height: new(uint64), Blocks: [][]byte{[]byte("received")}})
}

type importPageFailure struct {
	replicationcap.BlockImporter
	failure error
}

func (i importPageFailure) Import(context.Context, core.Block, *core.ExecutionResult) error {
	return i.failure
}
func TestSyncImportMixedAlreadyCommittedRemainsLocal(t *testing.T) {
	failure := errors.New("commit database failed")
	for _, test := range []struct {
		err   error
		local bool
	}{
		{err: core.ErrAlreadyCommitted},
		{err: errors.Join(core.ErrAlreadyCommitted)},
		{err: &replicationcap.LocalServiceError{Cause: errors.Join(core.ErrAlreadyCommitted, failure)}, local: true},
	} {
		p := &chainSync{SyncDeps: SyncDeps{Rules: importPageProtocol{}, Ledger: powTestLedger{}, Pool: powTestPool{}, Network: importPageNetwork{}, Router: directRouter{importPageNetwork{}}, Importer: importPageFailure{failure: test.err}}}
		_, err := p.syncPeer(context.Background(), "peer", nil)
		if test.local {
			var local *replicationcap.LocalServiceError
			if !errors.As(err, &local) || !errors.Is(err, failure) {
				t.Fatalf("local import fault swallowed as duplicate: %v", err)
			}
		} else if err != nil {
			t.Fatalf("pure duplicate rejected: %v", err)
		}
	}
}

type directRouter struct{ networkcap.Network }

func (r directRouter) Register(_ string, h messagecap.Handler) (messagecap.Registration, error) {
	return emptyRegistration{}, r.Handle(networkcap.Handler(h))
}
func (r directRouter) Request(ctx context.Context, peer, _ string, b []byte) ([]byte, error) {
	return r.Network.Request(ctx, peer, b)
}
func (directRouter) Broadcast(context.Context, string, []byte) (messagecap.BroadcastResult, error) {
	return messagecap.BroadcastResult{}, nil
}

type emptyRegistration struct{}

func (emptyRegistration) Close() error { return nil }

type linearProtocol struct {
	powTestProtocol
	parents map[core.ID]core.ID
}

func (p linearProtocol) Parent(b core.Block) (core.ID, error) { return p.parents[b.ID()], nil }

type countingLedger struct {
	chaincap.BranchLedger
	head  *core.ID
	reads *int
}

func (l countingLedger) Head(context.Context) (core.ID, error) { return *l.head, nil }
func (l countingLedger) Block(_ context.Context, id core.ID) (core.Block, error) {
	*l.reads++
	return powTestBlock(id), nil
}

// Regression (security review GCK-1 H-3): serving a sync request used to read
// and decode the whole canonical chain on every request. The canonical index is
// now cached and updated incrementally, including across reorganizations.
func TestSyncServeReadsBoundedAndFollowsReorg(t *testing.T) {
	parents := map[core.ID]core.ID{}
	id := func(prefix string, i int) core.ID {
		return core.ID(prefix + string(rune('A'+i/26)) + string(rune('a'+i%26)))
	}
	const height = 400
	for i := 1; i <= height; i++ {
		parents[id("b", i)] = id("b", i-1)
	}
	head, reads := id("b", height), 0
	p := &chainSync{SyncDeps: SyncDeps{Rules: linearProtocol{parents: parents}, Ledger: countingLedger{head: &head, reads: &reads}, Pool: powTestPool{}}}
	request := func(locator core.ID) []string {
		t.Helper()
		raw, _ := wirecodec.Marshal(syncMessage{Descriptor: p.Rules.Protocol(), Locator: [][]byte{[]byte(locator)}})
		out, e := p.handle(context.Background(), "test-peer", raw)
		if e != nil {
			t.Fatal(e)
		}
		var resp syncMessage
		if e = wirecodec.Unmarshal(out, &resp); e != nil {
			t.Fatal(e)
		}
		var got []string
		for _, b := range resp.Blocks {
			got = append(got, string(b))
		}
		return got
	}
	if got := request(id("b", height-2)); len(got) != 2 || got[0] != string(id("b", height-1)) || got[1] != string(head) {
		t.Fatalf("unexpected page %v", got)
	}
	reads = 0
	for range 50 {
		request(id("b", height-2))
	}
	if reads != 50*2 {
		t.Fatalf("repeated requests read %d blocks; want only the served pages", reads)
	}
	// Reorganize: replace the last two blocks with a three-block branch.
	parents[id("x", 1)] = id("b", height-2)
	parents[id("x", 2)] = id("x", 1)
	parents[id("x", 3)] = id("x", 2)
	head, reads = id("x", 3), 0
	got := request(id("b", height-3))
	want := []string{string(id("b", height-2)), string(id("x", 1)), string(id("x", 2)), string(id("x", 3))}
	if len(got) != len(want) {
		t.Fatalf("reorg page %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("reorg page %v, want %v", got, want)
		}
	}
	if reads > 3+len(want) {
		t.Fatalf("reorg update read %d blocks", reads)
	}
	if got := request(id("b", height)); len(got) != 32 || got[0] != string(id("b", 0)) {
		t.Fatalf("stale side-branch locator must fall back to genesis page: %d %v", len(got), got[:1])
	}
}

// sizedProtocol encodes a block as its ID padded to sizes[ID] bytes.
type sizedProtocol struct {
	linearProtocol
	sizes map[core.ID]int
}

func (p sizedProtocol) EncodeTransaction(core.Transaction) ([]byte, error) { return []byte("t"), nil }

func (p sizedProtocol) EncodeBlock(b core.Block) ([]byte, error) {
	out := []byte(b.ID() + "|")
	return append(out, make([]byte, max(0, p.sizes[b.ID()]-len(out)))...), nil
}
func (p sizedProtocol) DecodeBlock(raw []byte) (core.Block, error) {
	for i, c := range raw {
		if c == '|' {
			return powTestBlock(raw[:i]), nil
		}
	}
	return nil, errors.New("no ID")
}

type pageRouter struct {
	messagecap.MessageRouter
	server *chainSync
}

func (r pageRouter) Request(ctx context.Context, peer, _ string, raw []byte) ([]byte, error) {
	return r.server.handle(ctx, "client", raw)
}

type recordingImporter struct {
	replicationcap.BlockImporter
	ids *[]core.ID
}

func (i recordingImporter) Import(_ context.Context, b core.Block, _ *core.ExecutionResult) error {
	*i.ids = append(*i.ids, b.ID())
	return nil
}

// Regression (shard 12/16, VALIDATORS=7 wallet demo): a block holding the
// counter contract deploy encodes to 2.36 MB. The sync server refused any
// block above its 2 MiB page budget, so the block never reached a peer; each
// member that included the deploy lost its slot, the deploy never confirmed
// and the later Incr call waited behind it forever. A larger block must travel
// alone in its own page, between ordinary pages.
func TestSyncCarriesBlockAboveThePageBudgetAlone(t *testing.T) {
	parents := map[core.ID]core.ID{"a": "genesis", "big": "a", "c": "big"}
	sizes := map[core.ID]int{"a": 1 << 20, "big": 2355538, "c": 1 << 20}
	rules := sizedProtocol{linearProtocol{parents: parents}, sizes}
	head, reads := core.ID("c"), 0
	server := &chainSync{SyncDeps: SyncDeps{Rules: rules, Ledger: countingLedger{head: &head, reads: &reads}, Pool: powTestPool{}}}
	clientHead, clientReads := core.ID("genesis"), 0
	var imported []core.ID
	client := &chainSync{SyncDeps: SyncDeps{Rules: rules, Ledger: countingLedger{head: &clientHead, reads: &clientReads}, Pool: powTestPool{}, Router: pageRouter{server: server}, Importer: recordingImporter{ids: &imported}}}
	ctx := context.Background()
	cursor := []byte("genesis")
	for page := 0; page < 4 && string(cursor) != "c"; page++ {
		// An outstanding transaction must not share the large block's page.
		server.Pool = powTestPool{}
		if page == 1 {
			server.Pool = listPoWPool{txs: []core.Transaction{powTestBlock("pending")}}
		}
		var e error
		if cursor, e = client.syncPeer(ctx, "server", cursor); e != nil {
			t.Fatalf("page %d after %v: %v", page, imported, e)
		}
	}
	if len(imported) != 3 || imported[0] != "a" || imported[1] != "big" || imported[2] != "c" {
		t.Fatalf("imported %v, want [a big c]", imported)
	}
	// The lone page holds exactly the large block and no transactions; a
	// page with a large block beside another, or with transactions, is refused.
	big := make([]byte, 2355538)
	if !pageFits(syncMessage{Blocks: [][]byte{big}}) {
		t.Fatal("lone large block refused")
	}
	if pageFits(syncMessage{Blocks: [][]byte{big, []byte("x")}}) || pageFits(syncMessage{Blocks: [][]byte{big}, Transactions: [][]byte{[]byte("t")}}) {
		t.Fatal("large block accepted beside other items")
	}
}

// A peer cursor can point into a side branch pruned since the previous
// page. The next request must restart at a surviving common ancestor.
type prunedImporter struct {
	replicationcap.BlockImporter
	have    map[core.ID]bool
	parents map[core.ID]core.ID
}

func (i prunedImporter) Import(_ context.Context, b core.Block, _ *core.ExecutionResult) error {
	if !i.have[i.parents[b.ID()]] {
		return core.ErrNotFound
	}
	i.have[b.ID()] = true
	return nil
}

func TestSyncRecoversAfterCursorParentPruned(t *testing.T) {
	parents := map[core.ID]core.ID{"side": "genesis", "tip": "side"}
	rules := sizedProtocol{linearProtocol{parents: parents}, nil}
	head, local, reads := core.ID("tip"), core.ID("genesis"), 0
	server := &chainSync{SyncDeps: SyncDeps{Rules: rules, Ledger: countingLedger{head: &head, reads: &reads}, Pool: powTestPool{}}}
	imp := prunedImporter{parents: parents, have: map[core.ID]bool{"genesis": true}}
	client := &chainSync{SyncDeps: SyncDeps{Rules: rules, Ledger: countingLedger{head: &local, reads: &reads}, Pool: powTestPool{}, Router: pageRouter{server: server}, Importer: imp}}
	cursor, err := client.syncPeer(context.Background(), "server", []byte("side"))
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	cursor, err = client.syncPeer(context.Background(), "server", cursor)
	if err != nil || string(cursor) != "tip" || !imp.have["tip"] {
		t.Fatalf("stuck at %q after retry: %v", cursor, err)
	}
}

func TestSyncLocatorFollowsEqualHeightReorg(t *testing.T) {
	parents := map[core.ID]core.ID{"old": "genesis", "new": "genesis"}
	rules := sizedProtocol{linearProtocol{parents: parents}, nil}
	head, local, reads := core.ID("new"), core.ID("old"), 0
	server := &chainSync{SyncDeps: SyncDeps{Rules: rules, Ledger: countingLedger{head: &head, reads: &reads}, Pool: powTestPool{}}}
	var imported []core.ID
	client := &chainSync{SyncDeps: SyncDeps{Rules: rules, Ledger: countingLedger{head: &local, reads: &reads}, Pool: powTestPool{}, Router: pageRouter{server: server}, Importer: recordingImporter{ids: &imported}}}
	for _, tip := range []core.ID{"old", "new", "new"} {
		local = tip
		if _, err := client.syncPeer(context.Background(), "server", nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(imported) != 1 || imported[0] != "new" {
		t.Fatalf("stale branch locator: imported %v", imported)
	}
}

// Simulate a reorg followed by eviction between two independent ledger reads.
// No sleeps or scheduler assumptions: the first lookup at old triggers the move.
type switchingIndex struct {
	powTestLedger
	head   core.ID
	failAt string
	fault  error
}

func (l *switchingIndex) Head(context.Context) (core.ID, error) { return l.head, nil }
func (l *switchingIndex) lookup(stage string, id core.ID) error {
	if id == "old" && l.failAt == stage {
		l.head = "new"
		return l.fault
	}
	if id == "old" && l.head == "new" {
		return core.ErrNotFound
	}
	return nil
}
func (l *switchingIndex) LedgerHeight(_ context.Context, id core.ID) (uint64, error) {
	if id == "genesis" {
		return 0, nil
	}
	return 1, l.lookup("height", id)
}
func (l *switchingIndex) AncestorAt(_ context.Context, id core.ID, h uint64) (core.ID, error) {
	if err := l.lookup("ancestor", id); err != nil {
		return "", err
	}
	if h == 0 {
		return "genesis", nil
	}
	return id, nil
}
func (l *switchingIndex) Block(_ context.Context, id core.ID) (core.Block, error) {
	if err := l.lookup("block", id); err != nil {
		return nil, err
	}
	return powTestBlock(id), nil
}
func TestSyncEvictedAnchor(t *testing.T) {
	ctx := context.Background()
	for _, stage := range []string{"height", "ancestor", "block", "fallback"} {
		t.Run(stage, func(t *testing.T) {
			l := &switchingIndex{head: "old", failAt: stage, fault: core.ErrNotFound}
			var ledger SyncLedger = l
			if stage == "fallback" {
				l.failAt = "block"
				ledger = struct{ SyncLedger }{l}
			}
			p := &chainSync{SyncDeps: SyncDeps{Rules: powTestProtocol{}, Ledger: ledger, Pool: powTestPool{}}}
			raw, err := wirecodec.Marshal(p.message())
			if err != nil {
				t.Fatal(err)
			}
			data, err := p.handle(ctx, "peer", raw)
			if !errors.Is(err, core.ErrConflict) || len(data) != 0 || len(p.fatalErrors) != 0 {
				t.Fatalf("stale page: %v, fatal=%v", err, p.fatalErrors)
			}
			data, err = p.handle(ctx, "peer", raw)
			var page syncMessage
			if err != nil || wirecodec.Unmarshal(data, &page) != nil || len(page.Blocks) != 2 || string(page.Blocks[1]) != "new" {
				t.Fatalf("retry: %+v %v", page, err)
			}
			if stage != "block" {
				l.head = "old"
				if _, err = p.syncPeer(ctx, "peer", nil); !errors.Is(err, core.ErrConflict) {
					t.Fatalf("stale locator: %v", err)
				}
				req, err := p.peerRequest(ctx, "peer", nil)
				if err != nil || len(req.Locator) == 0 || string(req.Locator[0]) != "new" {
					t.Fatalf("retry locator: %+v %v", req, err)
				}
			}
		})
	}
}

func TestSyncAnchorFailureStillFatal(t *testing.T) {
	disk := errors.New("disk fault")
	for _, tc := range []struct {
		name   string
		ledger SyncLedger
		cause  error
	}{
		{"unchanged", &switchingIndex{head: "old"}, core.ErrNotFound},
		{"retained", powTestLedger{}, core.ErrNotFound},
		{"mixed", &switchingIndex{head: "new"}, errors.Join(core.ErrNotFound, disk)},
		{"probe failure", &switchingIndex{head: "new", failAt: "block", fault: disk}, core.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &chainSync{SyncDeps: SyncDeps{Ledger: tc.ledger}}
			err := p.anchorError(t.Context(), "old", tc.cause)
			var local *replicationcap.LocalServiceError
			if !errors.As(err, &local) || !errors.Is(err, tc.cause) {
				t.Fatalf("lost local failure: %v", err)
			}
			if tc.name == "probe failure" && !errors.Is(err, disk) {
				t.Fatalf("lost probe error: %v", err)
			}
		})
	}
}
