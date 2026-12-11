package backend

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
)

// TestBoltKillDuringUpdate verifies both a completed transaction and an
// interrupted transaction after an actual uncatchable process termination.
func TestBoltKillDuringUpdate(t *testing.T) {
	ctx := context.Background()
	if path := os.Getenv("GCK_CRASH_DB"); path != "" {
		f, err := NewBolt(BoltConfig{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		db, err := f.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = db.Update(ctx, func(w capstorage.Writer) error {
			if err := w.CreateNamespace("state"); err != nil {
				return err
			}
			return w.Put("state", []byte("committed"), []byte("durable"))
		}); err != nil {
			t.Fatal(err)
		}
		_ = db.Update(ctx, func(w capstorage.Writer) error {
			if err := w.Put("state", []byte("unfinished"), []byte("partial")); err != nil {
				return err
			}
			fmt.Println("ready")
			time.Sleep(time.Hour)
			return nil
		})
		return
	}
	path := filepath.Join(t.TempDir(), "chain.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestBoltKillDuringUpdate$")
	cmd.Env = append(os.Environ(), "GCK_CRASH_DB="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	ready := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(out)
		if scanner.Scan() {
			ready <- scanner.Text()
		} else {
			ready <- ""
		}
	}()
	select {
	case line := <-ready:
		if line != "ready" {
			t.Fatal("child exited before transaction was ready")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child timed out")
	}
	if err = cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	f, err := NewBolt(BoltConfig{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	db, err := f.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.View(ctx, func(r capstorage.Reader) error {
		value, e := r.Get("state", []byte("committed"))
		if e != nil || string(value) != "durable" {
			return fmt.Errorf("committed value %q: %v", value, e)
		}
		_, e = r.Get("state", []byte("unfinished"))
		if !errors.Is(e, capstorage.ErrNotFound) {
			return fmt.Errorf("unfinished value survived: %v", e)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
