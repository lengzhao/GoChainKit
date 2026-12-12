package backend

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
)

// Opt in: GCK_SOAK_ITERATIONS=10000 go test ./storage/backend -run TestBoltSoak -count=1 -timeout 1h
// Rewrites a fixed working set and repeatedly opens/closes the database. The
// warmup and generous limits allow caches to stabilize while detecting growth.
func TestBoltSoak(t *testing.T) {
	raw := os.Getenv("GCK_SOAK_ITERATIONS")
	if raw == "" {
		t.Skip("set GCK_SOAK_ITERATIONS for the periodic soak")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 100 {
		t.Fatal("GCK_SOAK_ITERATIONS must be at least 100")
	}
	path := filepath.Join(t.TempDir(), "soak.db")
	f, err := NewBolt(BoltConfig{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var baselineHeap uint64
	var baselineDisk int64
	baselineFD := -1
	for i := 0; i < n; i++ {
		db, err := f.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = db.Update(ctx, func(w capstorage.Writer) error {
			exists, e := w.HasNamespace("n")
			if e != nil {
				return e
			}
			if !exists {
				if e = w.CreateNamespace("n"); e != nil {
					return e
				}
			}
			for k := 0; k < 32; k++ {
				if e = w.Put("n", []byte(fmt.Sprintf("%03d", k)), make([]byte, 1024)); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
		if i == n/2 || i == n-1 {
			runtime.GC()
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			info, e := os.Stat(path)
			if e != nil {
				t.Fatal(e)
			}
			fds, e := os.ReadDir("/proc/self/fd")
			count := -1
			if e == nil {
				count = len(fds)
			}
			t.Logf("iteration=%d heap=%d disk=%d fds=%d", i+1, m.HeapAlloc, info.Size(), count)
			if i == n/2 {
				baselineHeap, baselineDisk, baselineFD = m.HeapAlloc, info.Size(), count
				continue
			}
			if m.HeapAlloc > baselineHeap+16<<20 {
				t.Errorf("heap grew by %d bytes", m.HeapAlloc-baselineHeap)
			}
			if info.Size() > baselineDisk+16<<20 {
				t.Errorf("database grew by %d bytes", info.Size()-baselineDisk)
			}
			if baselineFD >= 0 && count > baselineFD+4 {
				t.Errorf("file descriptors grew from %d to %d", baselineFD, count)
			}
		}
	}
}
