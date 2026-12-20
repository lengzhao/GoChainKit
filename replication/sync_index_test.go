package replication

import (
	"context"
	"reflect"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	"github.com/lengzhao/GoChainKit/core"
	storage "github.com/lengzhao/GoChainKit/storage"
)

// readCounter counts block reads and keeps the ledger's chain.AncestorIndex.
type readCounter struct {
	*storage.KVStore
	reads *int
}

func (l readCounter) Block(ctx context.Context, id core.ID) (core.Block, error) {
	*l.reads++
	return l.KVStore.Block(ctx, id)
}

// walkOnly hides chain.AncestorIndex, forcing the cached walk.
type walkOnly struct{ SyncLedger }

// GCK-18: with a ledger height index, sync serves the first page after start
// by reading only the page's blocks (no chain walk), and its pages equal the
// walk-based index before and after a reorganization.
func TestSyncServesFromLedgerHeightIndex(t *testing.T) {
	ctx := context.Background()
	p, executor, source := powFixture(t, "sync-index")
	main, alt := source(), source()
	alt.distinct(p, "alt")
	local, imp, _, _ := newLocal(t, p, executor, storage.SideBranchConfig{}, ImportConfig{})
	mainBlocks := main.mine(40)
	importAll(t, ctx, imp, mainBlocks)
	reads := 0
	counted := readCounter{local, &reads}
	indexed := &chainSync{SyncDeps: SyncDeps{Rules: p.(SyncProtocol), Ledger: counted, Pool: powTestPool{}}}
	page := func(s *chainSync, locator, cursor core.ID) syncMessage {
		t.Helper()
		req := syncMessage{Descriptor: p.Protocol(), Locator: [][]byte{[]byte(locator)}}
		if cursor != "" {
			req.Cursor = []byte(cursor)
		}
		raw, _ := wirecodec.Marshal(req)
		out, e := s.handle(ctx, "test-peer", raw)
		if e != nil {
			t.Fatal(e)
		}
		var resp syncMessage
		if e = wirecodec.Unmarshal(out, &resp); e != nil {
			t.Fatal(e)
		}
		return resp
	}
	genesis, _ := local.AncestorAt(ctx, mainBlocks[0].ID(), 0)
	resp := page(indexed, genesis, "")
	if len(resp.Blocks) != 32 || resp.Height == nil || *resp.Height != 40 {
		t.Fatalf("cold page: %d blocks, height %v", len(resp.Blocks), resp.Height)
	}
	if reads != len(resp.Blocks) {
		t.Fatalf("cold page read %d blocks; want only the %d served", reads, len(resp.Blocks))
	}
	importAll(t, ctx, imp, alt.mine(45))
	walk := &chainSync{SyncDeps: SyncDeps{Rules: p.(SyncProtocol), Ledger: walkOnly{local}, Pool: powTestPool{}}}
	for _, c := range []struct {
		name            string
		locator, cursor core.ID
	}{
		{"genesis", genesis, ""},
		{"stale main locator", mainBlocks[20].ID(), ""},
		{"stale main cursor", genesis, mainBlocks[30].ID()},
		{"unknown", "unknown", ""},
	} {
		a, b := page(indexed, c.locator, c.cursor), page(walk, c.locator, c.cursor)
		if !reflect.DeepEqual(a, b) || *a.Height != 45 {
			t.Fatalf("%s: indexed page differs from walk", c.name)
		}
	}
	// Back references must resolve on the supplied branch, even if the
	// canonical head has switched since the parent was selected.
	history := supervisedChain{counted}
	reads = 0
	if ancestor, err := history.AncestorAt(ctx, mainBlocks[39].ID(), 30); err != nil || ancestor != mainBlocks[29].ID() || reads != 0 {
		t.Fatalf("side ancestor %x, %d body reads: %v", ancestor, reads, err)
	}
	altHead, _ := alt.ledger.Head(ctx)
	mid, _ := local.AncestorAt(ctx, altHead, 30)
	// Another peer may already have supplied the rest of this page.
	for _, server := range []*chainSync{indexed, walk} {
		if n := len(page(server, altHead, mid).Blocks); n != 0 {
			t.Fatalf("older cursor replayed %d shared blocks", n)
		}
		if n := len(page(server, genesis, mid).Blocks); n != 15 {
			t.Fatalf("newer cursor ignored: %d blocks", n)
		}
	}
	a, b := page(indexed, mid, ""), page(walk, mid, "")
	if !reflect.DeepEqual(a, b) || len(a.Blocks) != 15 || string(a.Cursor) != string(altHead) {
		t.Fatalf("page above canonical locator: %d blocks", len(a.Blocks))
	}
}

type failingLocatorChain struct{ cachedChain }

func (c failingLocatorChain) at(ctx context.Context, h uint64) (core.ID, error) {
	if h == 0 {
		return "", core.ErrNotFound
	}
	return c.cachedChain.at(ctx, h)
}

func TestLocatorCachePublishesOnlyCompletePaths(t *testing.T) {
	var cache chainCache
	ctx := context.Background()
	first := cachedChain{ids: []core.ID{"genesis", "a", "b", "c"}}
	next := cachedChain{ids: []core.ID{"genesis", "a", "x", "y"}}
	old, err := cache.locatorFor(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cache.locatorFor(ctx, failingLocatorChain{next}); err != core.ErrNotFound {
		t.Fatalf("missing ancestor: %v", err)
	}
	if cache.locatorHead != first.tip() || !reflect.DeepEqual(cache.locator, old) {
		t.Fatal("failed rebuild replaced the published locator")
	}
	again, err := cache.locatorFor(ctx, failingLocatorChain{first})
	if err != nil || !reflect.DeepEqual(again, old) {
		t.Fatal("cache miss on unchanged head", err)
	}
	fresh, err := cache.locatorFor(ctx, next)
	if err != nil || !reflect.DeepEqual(fresh, [][]byte{[]byte("y"), []byte("x"), []byte("genesis")}) {
		t.Fatal("reorg locator", fresh, err)
	}
	if !reflect.DeepEqual(old, [][]byte{[]byte("c"), []byte("b"), []byte("genesis")}) {
		t.Fatal("previous locator mutated")
	}
}
