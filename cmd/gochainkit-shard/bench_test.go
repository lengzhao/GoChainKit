package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testFaucet(t *testing.T, n int) Faucet {
	t.Helper()
	dir := t.TempDir()
	f := Faucet{Keystore: dir}
	for k := range n {
		name := fmt.Sprintf("account-%03d", k)
		address, e := accountKey(context.Background(), dir, name)
		if e != nil {
			t.Fatal(e)
		}
		f.Accounts = append(f.Accounts, Account{Key: name, Address: fmt.Sprintf("%x", address[:])})
	}
	return f
}

func TestBenchKeysMemoryOnlyAndBoundCache(t *testing.T) {
	t.Setenv(passwordEnv, "bench-test-password")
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
	cache := filepath.Join(t.TempDir(), "keys.json")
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
		shard    uint32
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
