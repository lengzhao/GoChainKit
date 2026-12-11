package backend

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
)

// GCK_ENOSPC_DIR must be a disposable, size-limited filesystem. Filler writes
// are capped at 128 MiB so an accidentally unbounded filesystem fails the test.
func TestBoltENOSPCRecovery(t *testing.T) {
	dir := os.Getenv("GCK_ENOSPC_DIR")
	if dir == "" {
		t.Skip("set GCK_ENOSPC_DIR to a disposable size-limited filesystem")
	}
	dir, err := os.MkdirTemp(dir, "gck-enospc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ctx := context.Background()
	f, err := NewBolt(BoltConfig{Path: filepath.Join(dir, "chain.db")})
	if err != nil {
		t.Fatal(err)
	}
	db, err := f.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Update(ctx, func(w capstorage.Writer) error {
		if e := w.CreateNamespace("n"); e != nil {
			return e
		}
		return w.Put("n", []byte("old"), []byte("safe"))
	}); err != nil {
		t.Fatal(err)
	}
	fillerPath := filepath.Join(dir, "filler")
	filler, err := os.Create(fillerPath)
	if err != nil {
		t.Fatal(err)
	}
	var fillErr error
	for i := 0; i < 128; i++ {
		if _, fillErr = filler.Write(make([]byte, 1<<20)); fillErr != nil {
			break
		}
	}
	_ = filler.Close()
	if !errors.Is(fillErr, syscall.ENOSPC) {
		_ = db.Close()
		t.Fatalf("expected ENOSPC within 128 MiB, got %v", fillErr)
	}
	err = db.Update(ctx, func(w capstorage.Writer) error { return w.Put("n", []byte("large"), make([]byte, 4<<20)) })
	if err == nil || !strings.Contains(err.Error(), syscall.ENOSPC.Error()) {
		_ = db.Close()
		t.Fatalf("expected ENOSPC from database, got %v", err)
	}
	_ = db.Close()
	if err = os.Remove(fillerPath); err != nil {
		t.Fatal(err)
	}
	db, err = f.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.View(ctx, func(r capstorage.Reader) error {
		v, e := r.Get("n", []byte("old"))
		if e != nil || string(v) != "safe" {
			return fmt.Errorf("old value %q: %v", v, e)
		}
		_, e = r.Get("n", []byte("large"))
		if !errors.Is(e, capstorage.ErrNotFound) {
			return fmt.Errorf("partial write: %v", e)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = db.Update(ctx, func(w capstorage.Writer) error { return w.Put("n", []byte("after"), []byte("ok")) }); err != nil {
		t.Fatalf("write after freeing space: %v", err)
	}
}
