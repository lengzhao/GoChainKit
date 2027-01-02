package replication

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	messagecap "github.com/lengzhao/GoChainKit/cap/message"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
)

type recorder struct {
	mu        sync.Mutex
	committed []string
	reorgs    []int
	rejected  []string
	sync      []syncReport
}
type syncReport struct {
	local, best uint64
	known       bool
}

func (r *recorder) BlockCommitted(s string) {
	r.mu.Lock()
	r.committed = append(r.committed, s)
	r.mu.Unlock()
}
func (r *recorder) Reorg(d int) { r.mu.Lock(); r.reorgs = append(r.reorgs, d); r.mu.Unlock() }
func (r *recorder) BlockRejected(s string) {
	r.mu.Lock()
	r.rejected = append(r.rejected, s)
	r.mu.Unlock()
}
func (r *recorder) SyncStatus(local, best uint64, known bool) {
	r.mu.Lock()
	r.sync = append(r.sync, syncReport{local, best, known})
	r.mu.Unlock()
}

// observedRules accepts every block unless validate is set.
type observedRules struct {
	ImportProtocol
	validate error
}

func (observedRules) Protocol() core.ProtocolDescriptor                   { return powTestProtocol{}.Protocol() }
func (observedRules) Parent(core.Block) (core.ID, error)                  { return "parent", nil }
func (observedRules) Transactions(core.Block) ([]core.Transaction, error) { return nil, nil }
func (observedRules) ValidateCandidate(context.Context, core.ChainStore, core.Block, core.Block) error {
	return nil
}
func (r observedRules) ValidateBlock(context.Context, core.ChainStore, core.Block, core.Block, core.ExecutionResult) error {
	return r.validate
}

type observedLedger struct {
	snapshotLedger
	parentErr error
	change    chaincap.BranchChange
	importErr error
}

func (l observedLedger) Block(ctx context.Context, id core.ID) (core.Block, error) {
	if l.parentErr != nil {
		return nil, l.parentErr
	}
	return l.snapshotLedger.Block(ctx, id)
}
func (l observedLedger) Import(context.Context, core.ID, core.Block, core.ExecutionResult) (chaincap.BranchChange, error) {
	return l.change, l.importErr
}
func (observedLedger) Transaction(context.Context, core.ID) (core.ConfirmedTransaction, error) {
	return core.ConfirmedTransaction{}, core.ErrNotFound
}

type nopPool struct{ core.Mempool }

func (nopPool) Remove(context.Context, []core.ID) error                { return nil }
func (nopPool) Add(context.Context, core.Transaction) error            { return nil }
func (nopPool) Candidates(context.Context) ([]core.Transaction, error) { return nil, nil }

type okExecutor struct{ core.Executor }

func (okExecutor) Execute(context.Context, core.StateReader, core.Block) (core.ExecutionResult, error) {
	return core.ExecutionResult{}, nil
}

func TestImporterReportsSourceReorgAndRejections(t *testing.T) {
	ctx := context.Background()
	newImporter := func(rules observedRules, l observedLedger, obs observe.ChainObserver) *branchImporter {
		l.reader = errorReader{}
		return &branchImporter{ImportDeps: ImportDeps{Rules: rules, Ledger: l, Executor: okExecutor{}, Pool: nopPool{}, Observer: obs}}
	}
	rec := &recorder{}
	reorg := chaincap.BranchChange{OldHead: "a2", NewHead: "b3", Detached: []core.Block{powTestBlock("a2"), powTestBlock("a1")}, Attached: []core.Block{powTestBlock("b1"), powTestBlock("b2"), powTestBlock("b3")}}
	if e := newImporter(observedRules{}, observedLedger{change: reorg}, rec).Import(ctx, powTestBlock("b3"), nil); e != nil {
		t.Fatal(e)
	}
	same := chaincap.BranchChange{OldHead: "h", NewHead: "h"}
	if e := newImporter(observedRules{}, observedLedger{change: same}, rec).Import(ctx, powTestBlock("mine"), &core.ExecutionResult{}); e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(rec.committed, []string{observe.SourceImported, observe.SourceProduced}) || !slices.Equal(rec.reorgs, []int{2}) {
		t.Fatalf("committed %v reorgs %v", rec.committed, rec.reorgs)
	}

	rec = &recorder{}
	invalid := errors.New("bad state root")
	disk := errors.New("disk failure")
	cases := []struct {
		rules observedRules
		l     observedLedger
	}{
		{observedRules{validate: invalid}, observedLedger{}},
		{observedRules{}, observedLedger{parentErr: core.ErrNotFound}},
		{observedRules{}, observedLedger{importErr: core.ErrAlreadyCommitted}},
		{observedRules{}, observedLedger{importErr: core.ErrConflict}},
		{observedRules{}, observedLedger{importErr: disk}},                                // local fault
		{observedRules{}, observedLedger{importErr: context.Canceled}},                    // cancellation
		{observedRules{}, observedLedger{parentErr: errors.Join(disk, core.ErrNotFound)}}, // local
	}
	for _, c := range cases {
		if e := newImporter(c.rules, c.l, rec).Import(ctx, powTestBlock("x"), nil); e == nil {
			t.Fatal("import accepted")
		}
	}
	want := []string{observe.RejectInvalid, observe.RejectUnknownParent, observe.RejectDuplicate, observe.RejectConflict}
	if !slices.Equal(rec.rejected, want) || len(rec.committed) != 0 {
		t.Fatalf("rejected %v want %v (committed %v)", rec.rejected, want, rec.committed)
	}
}

func TestImporterWithoutObserver(t *testing.T) {
	l := observedLedger{importErr: core.ErrConflict}
	l.reader = errorReader{}
	imp := &branchImporter{ImportDeps: ImportDeps{Rules: observedRules{}, Ledger: l, Executor: okExecutor{}, Pool: nopPool{}}}
	if e := imp.Import(context.Background(), powTestBlock("x"), nil); !errors.Is(e, core.ErrConflict) {
		t.Fatal(e)
	}
}

type heightRouter struct {
	messagecap.MessageRouter
	height *uint64
}

func (r heightRouter) Request(context.Context, string, string, []byte) ([]byte, error) {
	return wirecodec.Marshal(syncMessage{Descriptor: powTestProtocol{}.Protocol(), Height: r.height})
}

func TestSyncReportsPeerHeightAndGap(t *testing.T) {
	ctx := context.Background()
	parents := map[core.ID]core.ID{"g": "", "b1": "g", "b2": "b1"}
	head, reads := core.ID("b2"), 0
	ledger := countingLedger{head: &head, reads: &reads}
	rules := linearProtocol{parents: parents}

	// The responder advertises its canonical height.
	server := &chainSync{SyncDeps: SyncDeps{Rules: rules, Ledger: ledger, Pool: powTestPool{}}}
	raw, _ := wirecodec.Marshal(syncMessage{Descriptor: rules.Protocol()})
	out, e := server.handle(ctx, "test-peer", raw)
	if e != nil {
		t.Fatal(e)
	}
	var resp syncMessage
	if e = wirecodec.Unmarshal(out, &resp); e != nil || resp.Height == nil || *resp.Height != 2 {
		t.Fatalf("height not advertised: %v %+v", e, resp.Height)
	}

	rec := &recorder{}
	peerHeight := uint64(10)
	client := &chainSync{SyncDeps: SyncDeps{Rules: rules, Ledger: ledger, Pool: powTestPool{}, Router: heightRouter{height: &peerHeight}, Observer: rec}}
	if _, e = client.syncPeer(ctx, "peer-a", nil); e != nil {
		t.Fatal(e)
	}
	// Reject incomplete responses before updating metrics.
	legacy := &chainSync{SyncDeps: SyncDeps{Rules: rules, Ledger: ledger, Pool: powTestPool{}, Router: heightRouter{}, Observer: rec}}
	if _, e = legacy.syncPeer(ctx, "peer-b", nil); e == nil {
		t.Fatal("missing height accepted")
	}
	client.reportSync(ctx, []string{"peer-a"})
	legacy.reportSync(ctx, []string{"peer-b"})
	client.reportSync(ctx, nil) // peer-a disconnected: its claim is dropped
	want := []syncReport{{2, 10, true}, {2, 0, false}, {2, 0, false}}
	if !slices.Equal(rec.sync, want) {
		t.Fatalf("sync reports %v want %v", rec.sync, want)
	}
	if len(client.peerHeights) != 0 {
		t.Fatal("disconnected peer height retained")
	}
}
