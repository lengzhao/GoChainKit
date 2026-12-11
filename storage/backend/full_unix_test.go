//go:build unix

package backend

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
)

// A child process gets a file size limit, giving bbolt a real write failure
// without filling the host filesystem. The parent verifies recovery afterwards.
func TestBoltWriteLimitRecovery(t *testing.T) {
	ctx := context.Background()
	if path := os.Getenv("GCK_LIMIT_DB"); path != "" {
		signal.Ignore(syscall.SIGXFSZ)
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 1 << 20, Max: 1 << 20}); err != nil {
			t.Fatal(err)
		}
		f, _ := NewBolt(BoltConfig{Path: path})
		db, err := f.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		err = db.Update(ctx, func(w capstorage.Writer) error { return w.Put("n", []byte("large"), make([]byte, 4<<20)) })
		if !errors.Is(err, capstorage.ErrCommitUnknown) || !strings.Contains(err.Error(), syscall.EFBIG.Error()) {
			t.Fatalf("expected file-size limit error, got %v", err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "limited.db")
	f, err := NewBolt(BoltConfig{Path: path})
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
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestBoltWriteLimitRecovery$")
	cmd.Env = append(os.Environ(), "GCK_LIMIT_DB="+path)
	if out, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("limited child: %v\n%s", e, out)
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
		t.Fatalf("write after limit removed: %v", err)
	}
}
