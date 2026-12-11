package storage

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/observe"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	protocol "github.com/lengzhao/GoChainKit/protocol/kv"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

type storageRecorder struct {
	mu  sync.Mutex
	ops map[string]int
}

func (r *storageRecorder) StorageError(op string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ops == nil {
		r.ops = map[string]int{}
	}
	r.ops[op]++
}
func (r *storageRecorder) count(op string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ops[op]
}

// faultBackend injects backend failures into an in-memory database.
type faultBackend struct {
	failRead, failCommit *atomic.Bool
}

var errDisk = errors.New("injected disk failure")

func (f faultBackend) Open(ctx context.Context) (capstorage.Database, error) {
	db, e := backend.NewMemory().Open(ctx)
	return faultDB{db, f}, e
}

type faultDB struct {
	capstorage.Database
	f faultBackend
}

func (d faultDB) View(ctx context.Context, fn func(capstorage.Reader) error) error {
	return d.Database.View(ctx, func(r capstorage.Reader) error { return fn(faultReader{r, d.f}) })
}
func (d faultDB) Update(ctx context.Context, fn func(capstorage.Writer) error) error {
	e := d.Database.Update(ctx, fn)
	if e == nil && d.f.failCommit.Load() {
		return errors.Join(capstorage.ErrCommitUnknown, errDisk)
	}
	return e
}

type faultReader struct {
	capstorage.Reader
	f faultBackend
}

func (r faultReader) Get(n string, k []byte) ([]byte, error) {
	if r.f.failRead.Load() {
		return nil, errDisk
	}
	return r.Reader.Get(n, k)
}

func TestKVStoreReportsOnlyBackendFailures(t *testing.T) {
	ctx := context.Background()
	p, _ := protocol.New(protocol.Config{ChainID: "observed"})
	f := faultBackend{new(atomic.Bool), new(atomic.Bool)}
	rec := &storageRecorder{}
	s, e := NewKV(KVConfig{}, KVDeps{Protocol: p, Backend: f, Observer: rec})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Start(ctx); e != nil {
		t.Fatal(e)
	}
	defer s.Stop(ctx)
	commit := func() error {
		head, _ := s.Head(ctx)
		parent, _ := s.Block(ctx, head)
		draft, _ := p.Draft(ctx, parent, nil)
		root, _ := p.CommitState(ctx, nil, nil, nil)
		r := core.ExecutionResult{Parent: head, BlockID: draft.ID(), StateRoot: root}
		b, e := p.Finalize(ctx, draft, r)
		if e != nil {
			t.Fatal(e)
		}
		r.BlockID = b.ID()
		if e = s.Commit(ctx, head, b, r); e != nil {
			return e
		}
		return s.Commit(ctx, head, b, r) // duplicate: a callback error, not a fault
	}
	// Normal operation, not-found reads and logical commit refusals are silent.
	if e = commit(); !errors.Is(e, core.ErrAlreadyCommitted) {
		t.Fatal(e)
	}
	if _, e = s.Block(ctx, "missing"); !errors.Is(e, core.ErrNotFound) {
		t.Fatal(e)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _ = s.Head(canceled)
	if rec.count(observe.StorageRead)+rec.count(observe.StorageCommit) != 0 {
		t.Fatalf("benign outcomes counted: %v", rec.ops)
	}

	f.failRead.Store(true)
	if _, e = s.Head(ctx); !errors.Is(e, errDisk) {
		t.Fatal(e)
	}
	f.failRead.Store(false)
	if rec.count(observe.StorageRead) != 1 {
		t.Fatalf("read failure not counted once: %v", rec.ops)
	}

	f.failCommit.Store(true)
	if e = commit(); !errors.Is(e, core.ErrCommitUnknown) {
		t.Fatal(e)
	}
	if rec.count(observe.StorageCommit) != 1 {
		t.Fatalf("commit failure not counted once: %v", rec.ops)
	}
}

func TestKVStoreWithoutObserverUsesRawDatabase(t *testing.T) {
	p, _ := protocol.New(protocol.Config{ChainID: "raw"})
	s, e := NewKV(KVConfig{}, KVDeps{Protocol: p, Backend: backend.NewMemory()})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Start(context.Background()); e != nil {
		t.Fatal(e)
	}
	defer s.Stop(context.Background())
	if _, ok := s.db.(observedDatabase); ok {
		t.Fatal("database wrapped without an observer")
	}
}
