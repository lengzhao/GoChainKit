package integration

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	pow "github.com/lengzhao/GoChainKit/protocol/powkv"
)

// GCK_NODE_SOAK_BLOCKS=1000 go test ./tests/integration -run '^TestPoWNodeSoak$' -count=1 -timeout 1h -v
func TestPoWNodeSoak(t *testing.T) {
	raw := os.Getenv("GCK_NODE_SOAK_BLOCKS")
	if raw == "" {
		t.Skip("set GCK_NODE_SOAK_BLOCKS for the periodic node soak")
	}
	nblocks, err := strconv.Atoi(raw)
	if err != nil || nblocks < 100 {
		t.Fatal("GCK_NODE_SOAK_BLOCKS must be at least 100")
	}
	p, err := pow.New(pow.Config{ChainID: "node-soak", StateCommitment: "state-tree/v1"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	n := startPoWNode(t, p, dir)
	sample := func() (uint64, int64, int) {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		info, e := os.Stat(filepath.Join(dir, "chain.db"))
		if e != nil {
			t.Fatal(e)
		}
		fd := -1
		if entries, e := os.ReadDir("/proc/self/fd"); e == nil {
			fd = len(entries)
		}
		return m.HeapAlloc, info.Size(), fd
	}
	minePoW(t, n, nblocks/2)
	h1, d1, f1 := sample()
	minePoW(t, n, nblocks-nblocks/2)
	h2, d2, f2 := sample()
	t.Logf("half: heap=%d disk=%d fds=%d; final: heap=%d disk=%d fds=%d", h1, d1, f1, h2, d2, f2)
	if h2 > h1+64<<20 {
		t.Errorf("heap grew by %d bytes", h2-h1)
	}
	// Chain history is retained, so some disk growth is expected. Catch runaway
	// growth rather than claiming a constant-size blockchain.
	if d2 > d1+int64(nblocks-nblocks/2)*(1<<20) {
		t.Errorf("database growth exceeded 1 MiB per block: %d", d2-d1)
	}
	if f1 >= 0 && f2 > f1+8 {
		t.Errorf("file descriptors grew from %d to %d", f1, f2)
	}
	head, err := n.ledger.Head(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = n.ledger.Block(context.Background(), head); err != nil {
		t.Fatal(err)
	}
}
