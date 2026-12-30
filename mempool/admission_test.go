package mempool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
)

// verdict is the scripted admission of one transaction label.
type verdict struct {
	admission core.Admission
	reject    bool
}

// checkingProtocol adds scripted stateful admission to the test format.
type checkingProtocol struct {
	*testprotocol.Format
	mu       sync.Mutex
	verdicts map[string]verdict
	checks   int
}

func (p *checkingProtocol) set(label string, v verdict) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verdicts[label] = v
}
func (p *checkingProtocol) CheckAdmission(ctx context.Context, _ core.ChainStore, head core.Block, _ core.StateReader, t core.Transaction) (core.Admission, error) {
	if err := ctx.Err(); err != nil {
		return core.Admission{}, err
	}
	if head == nil {
		return core.Admission{}, fmt.Errorf("missing head")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checks++
	v := p.verdicts[t.(testprotocol.Tx).Label]
	if v.reject {
		return core.Admission{}, &core.TransactionError{TransactionID: t.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("scripted rejection")}
	}
	return v.admission, nil
}

type stubBlock core.ID

func (b stubBlock) ID() core.ID { return core.ID(b) }

type emptyState struct{}

func (emptyState) Get(context.Context, []byte) ([]byte, error) { return nil, core.ErrNotFound }
func (emptyState) Scan(context.Context, []byte, func(key, value []byte) error) error {
	return nil
}
func (emptyState) Root() core.Commitment { return "" }
func (emptyState) Close() error          { return nil }

// headLedger is a read view whose canonical head the test advances.
type headLedger struct {
	mu       sync.Mutex
	protocol core.ProtocolDescriptor
	owner    *core.LedgerIdentity
	head     core.ID
	height   int
}

func (l *headLedger) Protocol() core.ProtocolDescriptor { return l.protocol }
func (l *headLedger) LedgerID() *core.LedgerIdentity    { return l.owner }
func (l *headLedger) Head(ctx context.Context) (core.ID, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.head, ctx.Err()
}
func (l *headLedger) Block(_ context.Context, id core.ID) (core.Block, error) {
	return stubBlock(id), nil
}
func (l *headLedger) Receipt(context.Context, core.ID) (core.Receipt, error) {
	return core.Receipt{}, core.ErrNotFound
}
func (l *headLedger) Snapshot(context.Context, core.ID) (core.StateReader, error) {
	return emptyState{}, nil
}
func (l *headLedger) advance() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.height++
	l.head = core.ID(fmt.Sprintf("head-%d", l.height))
}

type fixture struct {
	pool     *pool
	protocol *checkingProtocol
	ledger   *headLedger
	clock    time.Time
}

func newFixture(t *testing.T, cfg MemoryConfig) *fixture {
	t.Helper()
	format := testprotocol.New("custom")
	f := &fixture{protocol: &checkingProtocol{Format: format, verdicts: map[string]verdict{}}, ledger: &headLedger{protocol: format.Protocol(), owner: core.NewLedgerIdentity(), head: "head-0"}, clock: time.Unix(1_700_000_000, 0)}
	if cfg.MaxBytes == 0 {
		cfg.MaxBytes = 1 << 20
	}
	p, err := NewMemory(cfg, Deps{Protocol: f.protocol, Ledger: f.ledger})
	if err != nil {
		t.Fatal(err)
	}
	f.pool = p.(*pool)
	f.pool.now = func() time.Time { return f.clock }
	return f
}
func (f *fixture) add(label string, v verdict) error {
	f.protocol.set(label, v)
	return f.pool.Add(context.Background(), testprotocol.Tx{Label: label})
}
func (f *fixture) labels(t *testing.T) map[string]bool {
	t.Helper()
	got, err := f.pool.Candidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, tx := range got {
		out[tx.(testprotocol.Tx).Label] = true
	}
	return out
}

var (
	ready    = verdict{}
	deferred = verdict{admission: core.Admission{Deferred: true}}
	rejected = verdict{reject: true}
)

func from(sender string, v verdict) verdict { v.admission.Sender = sender; return v }

func TestDeferredFloodCannotBlockExecutable(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 8, MaxDeferred: 2})
	for i := range 50 {
		if err := f.add(fmt.Sprintf("spam-%d", i), deferred); err != nil {
			t.Fatal("deferred flood refused instead of rotating", err)
		}
	}
	if f.pool.deferred != 2 || len(f.pool.entries) != 2 {
		t.Fatalf("deferred bound not enforced: %d/%d", f.pool.deferred, len(f.pool.entries))
	}
	if got := f.labels(t); !got["spam-48"] || !got["spam-49"] {
		t.Fatal("oldest deferred entries not evicted first", got)
	}
	for i := range 8 {
		if err := f.add(fmt.Sprintf("good-%d", i), ready); err != nil {
			t.Fatal("executable transaction blocked by deferred entries", i, err)
		}
	}
	got := f.labels(t)
	if len(got) != 8 || f.pool.deferred != 0 {
		t.Fatal("executable entries must displace deferred ones", got)
	}
	if err := f.add("good-late", ready); !errors.Is(err, core.ErrFull) {
		t.Fatal("pool of executable entries must refuse, not evict", err)
	}
	if err := f.add("spam-late", deferred); !errors.Is(err, core.ErrFull) {
		t.Fatal("deferred entry displaced executable one", err)
	}
}

func TestByteBoundEvictsDeferredOnlyWhenItFits(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 100, MaxDeferred: 100})
	one, _ := f.protocol.EncodeTransaction(testprotocol.Tx{Label: "d-0"})
	f.pool.cfg.MaxBytes = 3 * len(one)
	for i := range 3 {
		if err := f.add(fmt.Sprintf("d-%d", i), deferred); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.add("e-0", ready); err != nil {
		t.Fatal("byte bound did not evict deferred", err)
	}
	if got := f.labels(t); got["d-0"] || !got["d-1"] || !got["e-0"] {
		t.Fatal("unexpected eviction", got)
	}
	f.protocol.set("huge", ready)
	if err := f.pool.Add(context.Background(), testprotocol.Tx{Label: "huge", Body: make([]byte, 4*len(one))}); !errors.Is(err, core.ErrFull) {
		t.Fatal(err)
	}
	if len(f.labels(t)) != 3 {
		t.Fatal("hopeless insert evicted entries")
	}
}

func TestDeferredTTL(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 10, DeferredTTL: "1m"})
	if err := f.add("waiting", deferred); err != nil {
		t.Fatal(err)
	}
	if err := f.add("ready", ready); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(59 * time.Second)
	if got := f.labels(t); !got["waiting"] {
		t.Fatal("expired early")
	}
	f.clock = f.clock.Add(time.Second)
	if got := f.labels(t); got["waiting"] || !got["ready"] {
		t.Fatal("deferred entry outlived its TTL or executable entry expired", got)
	}
}

func TestHeadAdvanceReclassifies(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 10, DeferredTTL: "1m"})
	for _, label := range []string{"stays", "spent", "promoted", "demoted"} {
		v := ready
		if label == "promoted" {
			v = deferred
		}
		if err := f.add(label, v); err != nil {
			t.Fatal(err)
		}
	}
	checks := f.protocol.checks
	f.labels(t)
	if f.protocol.checks != checks {
		t.Fatal("rechecked without a head change")
	}
	f.protocol.set("spent", rejected)
	f.protocol.set("promoted", ready)
	f.protocol.set("demoted", deferred)
	f.clock = f.clock.Add(50 * time.Second)
	f.ledger.advance()
	got := f.labels(t)
	if got["spent"] || !got["stays"] || !got["promoted"] || !got["demoted"] {
		t.Fatal("head advance did not evict only invalid entries", got)
	}
	if f.pool.deferred != 1 {
		t.Fatal("deferred count not reclassified", f.pool.deferred)
	}
	// "promoted" waited 50s while deferred; it is now executable and keeps no
	// TTL. "demoted" only starts its TTL now.
	f.clock = f.clock.Add(30 * time.Second)
	if got := f.labels(t); !got["promoted"] || !got["demoted"] {
		t.Fatal("TTL measured from admission rather than from deferral", got)
	}
	f.clock = f.clock.Add(30 * time.Second)
	if got := f.labels(t); got["demoted"] {
		t.Fatal("demoted entry never expired")
	}
}

func TestReclassificationKeepsDeferredBound(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 10, MaxDeferred: 2})
	for i := range 6 {
		if err := f.add(fmt.Sprintf("t-%d", i), ready); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 6 {
		f.protocol.set(fmt.Sprintf("t-%d", i), deferred)
	}
	f.ledger.advance()
	if got := f.labels(t); len(got) != 2 || !got["t-4"] || !got["t-5"] || f.pool.deferred != 2 {
		t.Fatal("reclassified entries exceeded deferred bound", got)
	}
}

func TestSenderQuotaAndNonceWindow(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 10, MaxPerSender: 2, NonceWindow: 3})
	for i := range 2 {
		if err := f.add(fmt.Sprintf("a-%d", i), from("alice", ready)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.add("a-2", from("alice", ready)); !errors.Is(err, core.ErrFull) {
		t.Fatal("sender quota not enforced", err)
	}
	if err := f.add("b-0", from("bob", ready)); err != nil {
		t.Fatal("quota leaked across senders", err)
	}
	if err := f.pool.Remove(context.Background(), []core.ID{testprotocol.Tx{Label: "a-0"}.ID()}); err != nil {
		t.Fatal(err)
	}
	if err := f.add("a-2", from("alice", ready)); err != nil {
		t.Fatal("quota not released by removal", err)
	}
	within := from("carol", deferred)
	within.admission.Gap = 3
	if err := f.add("c-3", within); err != nil {
		t.Fatal(err)
	}
	beyond := within
	beyond.admission.Gap = 4
	if err := f.add("c-4", beyond); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("nonce window not enforced", err)
	}
}

func TestRejectedAdmissionIsInvalidTransactionOnly(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 10})
	err := f.add("bad", rejected)
	if err == nil || errors.Unwrap(err) != core.ErrInvalidTransaction {
		t.Fatal("rejection must unwrap to the bare sentinel for HTTP 422 and sync", err)
	}
	if len(f.labels(t)) != 0 {
		t.Fatal("rejected transaction admitted")
	}
}

func TestStatelessWithoutLedger(t *testing.T) {
	format := testprotocol.New("custom")
	checking := &checkingProtocol{Format: format, verdicts: map[string]verdict{"x": rejected}}
	p, err := NewMemory(MemoryConfig{MaxTransactions: 1, MaxBytes: 4096}, Deps{Protocol: checking})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Add(context.Background(), testprotocol.Tx{Label: "x"}); err != nil {
		t.Fatal("checker used without ledger", err)
	}
	for _, bad := range []MemoryConfig{{MaxTransactions: 2, MaxBytes: 1, MaxDeferred: 3}, {MaxTransactions: 2, MaxBytes: 1, DeferredTTL: "25h"}, {MaxTransactions: 2, MaxBytes: 1, DeferredTTL: "soon"}, {MaxTransactions: 2, MaxBytes: 1, MaxPerSender: -1}} {
		if _, err := NewMemory(bad, Deps{Protocol: format}); err == nil {
			t.Fatal("accepted invalid configuration", bad)
		}
	}
}

func TestConcurrentStatefulAccess(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 16, MaxDeferred: 4, MaxPerSender: 3})
	ctx := context.Background()
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 40 {
				label := fmt.Sprintf("w%d-%d", w, i)
				v := from(fmt.Sprintf("s%d", i%5), ready)
				if i%3 == 0 {
					v = deferred
				}
				if i%7 == 0 {
					v = rejected
				}
				f.protocol.set(label, v)
				err := f.pool.Add(ctx, testprotocol.Tx{Label: label})
				if err != nil && !errors.Is(err, core.ErrFull) && !errors.Is(err, core.ErrInvalidTransaction) {
					t.Error(err)
				}
				if i%5 == 0 {
					f.ledger.advance()
				}
				got, err := f.pool.Candidates(ctx)
				if err != nil {
					t.Error(err)
				}
				if len(got) > 0 && i%4 == 0 {
					if err := f.pool.Remove(ctx, []core.ID{got[0].ID()}); err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
	wg.Wait()
	f.pool.mu.Lock()
	defer f.pool.mu.Unlock()
	deferredCount, senders, size := 0, map[string]int{}, 0
	for _, e := range f.pool.entries {
		if e.deferred {
			deferredCount++
		}
		if e.sender != "" {
			senders[e.sender]++
		}
		size += len(e.data)
	}
	if deferredCount != f.pool.deferred || size != f.pool.bytes || len(f.pool.entries) != len(f.pool.ids) || len(f.pool.entries) > 16 || deferredCount > 4 {
		t.Fatal("pool accounting drifted")
	}
	for s, n := range senders {
		if f.pool.senders[s] != n || n > 3 {
			t.Fatal("sender accounting drifted", s, n, f.pool.senders[s])
		}
	}
}

func TestBlockedFeeDoesNotUnlockNonceChain(t *testing.T) {
	f := newFixture(t, MemoryConfig{MaxTransactions: 16})
	ctx := t.Context()
	if err := f.add("a", from("sender", ready)); err != nil {
		t.Fatal(err)
	}
	if err := f.add("b", verdict{admission: core.Admission{Sender: "sender", Gap: 1, Deferred: true, Blocked: true, Reason: "FeeTooLow"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.add("c", verdict{admission: core.Admission{Sender: "sender", Gap: 2, Deferred: true}}); err != nil {
		t.Fatal(err)
	}
	id := testprotocol.Tx{Label: "b"}.ID()
	if txs, err := f.pool.Executable(ctx); err != nil || len(txs) != 1 || f.pool.PendingReason(id) != "FeeTooLow" {
		t.Fatal(txs, err)
	}
	f.protocol.set("b", verdict{admission: core.Admission{Sender: "sender", Gap: 1, Deferred: true, Reason: "NonceGap"}})
	f.ledger.advance()
	if txs, err := f.pool.Executable(ctx); err != nil || len(txs) != 3 || f.pool.PendingReason(id) != "NonceGap" {
		t.Fatal(txs, err)
	}
}
