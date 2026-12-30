package indexer_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	db "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/indexer"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

func id(n uint64) string { return fmt.Sprintf("%064x", n) }

var scope = indexer.Scope{Chain: id(42), Shard: 1}

type source func(uint64) (indexer.Block, error)

func (s source) At(_ context.Context, h uint64) (indexer.Block, error) { return s(h) }
func history(h uint64) (indexer.Block, error) {
	b := indexer.Block{Chain: scope.Chain, Height: h, ID: id(h + 1), Parent: id(h)}
	if h > 0 {
		b.Txs = []indexer.Transaction{{ID: id(10000 + h), From: id(1), To: id(1), Contract: id(8), Events: []string{"paid", "paid"}, Messages: []string{id(20000 + h)}}}
	}
	return b, nil
}
func start(t *testing.T, store db.Backend, batch int) *indexer.Index {
	t.Helper()
	x, e := indexer.New(indexer.Config{Batch: batch}, indexer.Deps{Backend: store})
	if e != nil {
		t.Fatal(e)
	}
	if e = x.Start(t.Context()); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if err := x.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return x
}
func TestHistoryRestartAndPagination(t *testing.T) {
	ctx := t.Context()
	store, e := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "history.db")})
	if e != nil {
		t.Fatal(e)
	}
	x := start(t, store, 100)
	head := indexer.Point{ID: id(4101), Height: 4100}
	at, e := x.Advance(ctx, scope, head, source(history))
	if e != nil || at.Height != 99 {
		t.Fatal(at, e)
	}
	if e = x.Stop(ctx); e != nil {
		t.Fatal(e)
	}
	x = start(t, store, 100)
	first := true
	src := source(func(h uint64) (indexer.Block, error) {
		if first && h != 99 {
			t.Fatalf("rebuilt from %d", h)
		}
		first = false
		return history(h)
	})
	for at != head {
		at, e = x.Advance(ctx, scope, head, src)
		if e != nil {
			t.Fatal(e)
		}
	}
	b, e := x.Block(ctx, scope, at, 1)
	if e != nil || b.ID != id(2) {
		t.Fatal(b, e)
	}
	page, e := x.List(ctx, scope, at, "address", id(1), "", 2)
	if e != nil || len(page.Rows) != 2 || page.Rows[0].Height != 4100 || page.Rows[1].Height != 4099 || page.Next == "" {
		t.Fatal(page, e)
	}
	at, e = x.Advance(ctx, scope, indexer.Point{Height: 4101, ID: id(4102)}, src)
	if e != nil {
		t.Fatal(e)
	}
	more, e := x.List(ctx, scope, at, "address", id(1), page.Next, 2)
	if e != nil || len(more.Rows) != 2 || more.Rows[0].Height != 4098 {
		t.Fatal(more, e)
	}
	for kind, value := range map[string]string{"message": id(20001), "contract": id(8), "event": "paid", "recent": ""} {
		p, e := x.List(ctx, scope, at, kind, value, "", 2)
		if e != nil || len(p.Rows) == 0 {
			t.Fatal(kind, p, e)
		}
	}
	other := scope
	other.Shard = 2
	if _, e = x.Head(ctx, other); !errors.Is(e, db.ErrNotFound) {
		t.Fatal("shard leak", e)
	}
	other = scope
	other.Chain = id(11)
	if _, e = x.Head(ctx, other); !errors.Is(e, db.ErrNotFound) {
		t.Fatal("chain leak", e)
	}
}

func TestReorgAndAtomicFailure(t *testing.T) {
	ctx := t.Context()
	x := start(t, backend.NewMemory(), 32)
	old, e := x.Advance(ctx, scope, indexer.Point{Height: 10, ID: id(11)}, source(history))
	if e != nil {
		t.Fatal(e)
	}
	page, e := x.List(ctx, scope, old, "recent", "", "", 1)
	if e != nil {
		t.Fatal(e)
	}
	next := indexer.Point{Height: 10, ID: id(110)}
	fork := source(func(h uint64) (indexer.Block, error) {
		b, _ := history(h)
		if h >= 4 {
			b.ID = id(100 + h)
			if h > 4 {
				b.Parent = id(99 + h)
			}
			b.Txs = nil
		}
		if h == 10 {
			b.Txs = []indexer.Transaction{{ID: id(91), To: id(2)}, {ID: id(92), From: id(2)}}
		}
		return b, nil
	})
	for _, fault := range []string{"offline", "duplicate", "parent", "chain"} {
		_, e = x.Advance(ctx, scope, next, source(func(h uint64) (indexer.Block, error) {
			b, _ := fork(h)
			if h == 9 {
				switch fault {
				case "offline":
					return b, errors.New("offline")
				case "duplicate":
					b.Txs = []indexer.Transaction{{ID: id(10001)}}
				case "parent":
					b.Parent = id(90)
				case "chain":
					b.Chain = id(90)
				}
			}
			return b, nil
		}))
		if e == nil {
			t.Fatal("accepted", fault)
		}
		if _, e = x.Transaction(ctx, scope, old, id(10010)); e != nil {
			t.Fatal(fault, e)
		}
	}
	at, e := x.Advance(ctx, scope, next, fork)
	if e != nil || at != next {
		t.Fatal(at, e)
	}
	if _, e = x.Transaction(ctx, scope, at, id(10010)); !errors.Is(e, db.ErrNotFound) {
		t.Fatal("orphan tx", e)
	}
	if _, e = x.ByHash(ctx, scope, at, id(11)); !errors.Is(e, db.ErrNotFound) {
		t.Fatal("orphan hash", e)
	}
	if _, e = x.List(ctx, scope, at, "recent", "", page.Next, 1); !errors.Is(e, indexer.ErrStale) {
		t.Fatal("orphan cursor", e)
	}
	if _, e = x.Block(ctx, scope, old, 1); !errors.Is(e, indexer.ErrStale) {
		t.Fatal("stale head", e)
	}
	p, e := x.List(ctx, scope, at, "address", id(2), "", 2)
	if e != nil || len(p.Rows) != 2 || p.Rows[0].Index != 1 || p.Rows[1].Index != 0 {
		t.Fatal(p, e)
	}
	p, e = x.List(ctx, scope, at, "event", "paid", "", 10)
	if e != nil || len(p.Rows) != 3 || p.Rows[0].Height != 3 {
		t.Fatal(p, e)
	}
	at, e = x.Advance(ctx, scope, indexer.Point{Height: 1, ID: id(2)}, fork)
	if e != nil || at.Height != 1 {
		t.Fatal(at, e)
	}
}
