package loadtest

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	shardkeys "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/keys"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/nodeapi"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/workspace"
)

func testFaucet(t *testing.T, n int) workspace.Faucet {
	t.Helper()
	dir := t.TempDir()
	f := workspace.Faucet{Keystore: dir}
	for k := range n {
		name := fmt.Sprintf("account-%03d", k)
		address, e := shardkeys.AccountKey(context.Background(), dir, name)
		if e != nil {
			t.Fatal(e)
		}
		f.Accounts = append(f.Accounts, workspace.Account{Key: name, Address: fmt.Sprintf("%x", address[:])})
	}
	return f
}

func TestBenchKeysMemoryOnlyAndBoundCache(t *testing.T) {
	t.Setenv(shardkeys.PasswordEnv, "bench-test-password")
	ctx := context.Background()
	f := testFaucet(t, 2)

	// Default: keys stay in memory; nothing is written next to the keystore.
	before, _ := os.ReadDir(f.Keystore)
	keys, e := benchKeys(ctx, "p1", 0, f, "", 2)
	if e != nil || len(keys) != 2 {
		t.Fatal(keys, e)
	}
	after, _ := os.ReadDir(f.Keystore)
	if len(after) != len(before) {
		t.Fatal("memory-only key loading wrote files")
	}

	// Explicit cache: written 0600 and reused for the same network.
	cache := filepath.Join(t.TempDir(), "keys.cbor")
	if _, e = benchKeys(ctx, "p1", 0, f, cache, 2); e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(cache)
	if e != nil || st.Mode().Perm() != 0o600 {
		t.Fatal("cache not written 0600", st, e)
	}
	if again, e := benchKeys(ctx, "p1", 0, f, cache, 1); e != nil || again[0] != keys[0] {
		t.Fatal("cache not reused", e)
	}

	// Another platform or shard: the cache is refused.
	for _, c := range []struct {
		platform string
		shard    uint64
	}{{"p2", 0}, {"p1", 1}} {
		if _, e = benchKeys(ctx, c.platform, c.shard, f, cache, 1); e == nil || !strings.Contains(e.Error(), "belongs to") {
			t.Fatalf("cache used for %s/%d: %v", c.platform, c.shard, e)
		}
	}

	// A re-initialized network under the same platform label has new
	// accounts: the cached keys do not derive them, so the cache is refused.
	other := testFaucet(t, 2)
	if _, e = benchKeys(ctx, "p1", 0, other, cache, 2); e == nil || !strings.Contains(e.Error(), "derives") {
		t.Fatalf("stale cache used for new accounts: %v", e)
	}
}

// A finalized checkpoint names a block by ID: one at the same height on
// another branch must not make the counted chain's block final.
func TestFinalTimesMatchesCheckpointByID(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	chain := []benchBlock{{height: 1, id: "a1"}, {height: 2, id: "a2"}, {height: 3, id: "a3"}, {height: 4, id: "a4"}}

	// Another branch's block at height 3 was finalized: nothing here is final.
	if got := finalTimes(chain, map[string]time.Time{"b3": t0}); len(got) != 0 {
		t.Fatalf("other branch finalized this chain: %v", got)
	}

	// a2 final at t0+1s and a3 at t0+3s: a1 and a2 take the earliest time
	// of a final descendant; a4 is not final.
	got := finalTimes(chain, map[string]time.Time{"a2": t0.Add(time.Second), "a3": t0.Add(3 * time.Second), "b4": t0})
	want := map[int]time.Time{0: t0.Add(time.Second), 1: t0.Add(time.Second), 2: t0.Add(3 * time.Second)}
	if len(got) != len(want) {
		t.Fatalf("final blocks %v, want %v", got, want)
	}
	for i, at := range want {
		if !got[i].Equal(at) {
			t.Fatalf("block %d final at %v, want %v", i, got[i], at)
		}
	}

	// A later head finalizing a higher block first (the lower checkpoint is
	// observed later) still dates the ancestors by the earlier observation.
	got = finalTimes(chain, map[string]time.Time{"a1": t0.Add(5 * time.Second), "a3": t0.Add(2 * time.Second)})
	if !got[0].Equal(t0.Add(2 * time.Second)) {
		t.Fatalf("ancestor dated %v", got[0])
	}
}

// Stopping the watcher cancels a slow head request; run returns before the
// recorded maps are read (run with -race).
func TestFinWatchJoinsSlowRequest(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	w := newFinWatch(nodeapi.Client{HTTP: &http.Client{}}, []workspace.NodeLayout{{API: srv.URL}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.run(ctx) }()
	time.Sleep(50 * time.Millisecond) // request in flight
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not stop on cancel")
	}
	if len(w.seen) != 0 || len(w.finalized) != 0 {
		t.Fatal("recorded a head from a canceled request")
	}
}

func TestBenchParams(t *testing.T) {
	ok := func(rate float64, acc int, d, warm time.Duration, nodes int) error {
		return benchParams(rate, acc, d, warm, time.Second, nodes)
	}
	if e := ok(1000, 100, time.Minute, 10*time.Second, 21); e != nil {
		t.Fatal(e)
	}
	for _, e := range []error{
		ok(0, 100, time.Minute, 0, 21),
		ok(math.Inf(1), 100, time.Minute, 0, 21),
		ok(math.NaN(), 100, time.Minute, 0, 21),
		ok(1000, 0, time.Minute, 0, 21),
		ok(1000, 100, time.Minute, 0, 0),
		ok(1000, 100, time.Minute, time.Minute, 21),
		ok(1000, 100, time.Minute, -time.Second, 21),
		ok(1e12, 1, time.Minute, 0, 21),
	} {
		if e == nil {
			t.Fatal("invalid parameters accepted")
		}
	}
}
