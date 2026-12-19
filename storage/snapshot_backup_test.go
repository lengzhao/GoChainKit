package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestOnlineSnapshotRestore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	source := openStore(t, filepath.Join(dir, "source.db"))
	defer source.Stop(ctx)
	parent, block, result := candidate(t, source)
	if err := source.Commit(ctx, parent, block, result); err != nil {
		t.Fatal(err)
	}
	var snapshot bytes.Buffer
	if err := source.ExportSnapshot(ctx, &snapshot); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "restored.db")
	if err := RestoreSnapshot(ctx, bytes.NewReader(snapshot.Bytes()), target, KVDeps{Protocol: mustProtocol("dev")}); err != nil {
		t.Fatal(err)
	}
	restored := openStore(t, target)
	defer restored.Stop(ctx)
	head, err := restored.Head(ctx)
	if err != nil || head != block.ID() {
		t.Fatalf("head %v: %v", head, err)
	}
	if err := restored.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := RestoreSnapshot(ctx, bytes.NewReader(snapshot.Bytes()), target, KVDeps{Protocol: mustProtocol("dev")}); err == nil {
		t.Fatal("overwrote existing destination")
	}
	bad := append([]byte(nil), snapshot.Bytes()...)
	bad[len(bad)/2] ^= 1
	broken := filepath.Join(dir, "broken.db")
	if err := RestoreSnapshot(ctx, bytes.NewReader(bad), broken, KVDeps{Protocol: mustProtocol("dev")}); err == nil {
		t.Fatal("accepted damaged snapshot")
	}
	if _, err := os.Stat(broken); !os.IsNotExist(err) {
		t.Fatalf("published damaged snapshot: %v", err)
	}
}

func TestRestoreRejectsWrongProtocolAndCancellation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	source := openStore(t, filepath.Join(dir, "source.db"))
	defer source.Stop(ctx)
	var snapshot bytes.Buffer
	if err := source.ExportSnapshot(ctx, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		chain string
	}{
		{"wrong-chain", ctx, "other"},
		{"cancelled", func() context.Context { c, cancel := context.WithCancel(ctx); cancel(); return c }(), "dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name+".db")
			if err := RestoreSnapshot(tc.ctx, bytes.NewReader(snapshot.Bytes()), path, KVDeps{Protocol: mustProtocol(tc.chain)}); err == nil {
				t.Fatal("restore succeeded")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("destination published: %v", err)
			}
		})
	}
}

type gatedSnapshotWriter struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
	bytes.Buffer
}

func (w *gatedSnapshotWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started); <-w.release })
	return w.Buffer.Write(p)
}

func TestExportViewRemainsConsistentDuringCommit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	source := openStore(t, filepath.Join(dir, "source.db"))
	defer source.Stop(ctx)
	original, err := source.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	parent, block, result := candidate(t, source)
	output := &gatedSnapshotWriter{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- source.ExportSnapshot(ctx, output) }()
	<-output.started
	commitDone := make(chan error, 1)
	go func() { commitDone <- source.Commit(ctx, parent, block, result) }()
	close(output.release)
	if err := <-commitDone; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "snapshot.db")
	if err := RestoreSnapshot(ctx, bytes.NewReader(output.Bytes()), path, KVDeps{Protocol: mustProtocol("dev")}); err != nil {
		t.Fatal(err)
	}
	restored := openStore(t, path)
	defer restored.Stop(ctx)
	head, err := restored.Head(ctx)
	if err != nil || head != original {
		t.Fatalf("restored head %v: %v", head, err)
	}
}

// A streaming exporter must reach the writer before collecting the ledger.
// Reject a failed output immediately and never publish truncated input.
func TestSnapshotOutputFailureAndTrailingData(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, filepath.Join(t.TempDir(), "source.db"))
	defer s.Stop(ctx)
	if err := s.ExportSnapshot(ctx, failingSnapshotWriter{}); err == nil {
		t.Fatal("ignored output error")
	}
	var b bytes.Buffer
	if err := s.ExportSnapshot(ctx, &b); err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{b.Bytes()[:len(b.Bytes())-1], append(append([]byte{}, b.Bytes()...), 0)} {
		path := filepath.Join(t.TempDir(), "bad.db")
		if err := RestoreSnapshot(ctx, bytes.NewReader(data), path, KVDeps{Protocol: mustProtocol("dev")}); err == nil {
			t.Fatal("accepted invalid archive")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("published invalid archive")
		}
	}
}

type failingSnapshotWriter struct{}

func (failingSnapshotWriter) Write([]byte) (int, error) { return 0, os.ErrPermission }

func TestSnapshotWritesBoundedFrames(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, filepath.Join(t.TempDir(), "source.db"))
	defer s.Stop(ctx)
	// Whole-archive encoding emits more than this; individual ledger records fit.
	if err := s.ExportSnapshot(ctx, boundedSnapshotWriter{}); err != nil {
		t.Fatal(err)
	}
}

type boundedSnapshotWriter struct{}

func (boundedSnapshotWriter) Write(p []byte) (int, error) {
	if len(p) > 512 {
		return 0, fmt.Errorf("unbounded archive write: %d", len(p))
	}
	return len(p), nil
}

func TestRestoreRejectsChecksumValidEmptyLedger(t *testing.T) {
	var archive bytes.Buffer
	archive.WriteString(snapshotMagic)
	archive.Write([]byte{0, 0, 0, 1, storageFormat[0], 0}) // format field followed by end record
	sum := sha256.Sum256(archive.Bytes())
	archive.Write(sum[:])
	dest := filepath.Join(t.TempDir(), "must-not-initialize.db")
	if err := RestoreSnapshot(context.Background(), &archive, dest, KVDeps{Protocol: mustProtocol("dev")}); err == nil {
		t.Fatal("accepted missing ledger and synthesized genesis")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("published non-ledger archive")
	}
}

func TestRestoreRejectsOldFormats(t *testing.T) {
	for _, format := range []byte{'3', '4'} {
		data := append([]byte(snapshotMagic), 0, 0, 0, 1, format)
		path := filepath.Join(t.TempDir(), "old.db")
		err := RestoreSnapshot(context.Background(), bytes.NewReader(data), path, KVDeps{Protocol: mustProtocol("dev")})
		if err == nil || err.Error() != "unsupported snapshot storage format" {
			t.Fatalf("format %c: %v", format, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("published old snapshot")
		}
	}
}
func TestRestoreRejectsUnsupportedVersionAndOversizedField(t *testing.T) {
	for name, data := range map[string][]byte{
		"version":  []byte("GCKSNAP2"),
		"format":   append([]byte(snapshotMagic), 0, 0, 0, 1, '9'),
		"oversize": append([]byte(snapshotMagic), 0xff, 0xff, 0xff, 0xff),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bad.db")
			if err := RestoreSnapshot(context.Background(), bytes.NewReader(data), path, KVDeps{Protocol: mustProtocol("dev")}); err == nil {
				t.Fatal("accepted unsupported input")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("published bad snapshot")
			}
		})
	}
}

func TestExportRejectsShortChecksumWrite(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, filepath.Join(t.TempDir(), "source.db"))
	defer s.Stop(ctx)
	var complete bytes.Buffer
	if err := s.ExportSnapshot(ctx, &complete); err != nil {
		t.Fatal(err)
	}
	if err := s.ExportSnapshot(ctx, &shortSnapshotWriter{remaining: complete.Len() - 1}); err == nil {
		t.Fatal("accepted truncated checksum write")
	}
}

type shortSnapshotWriter struct{ remaining int }

func (w *shortSnapshotWriter) Write(p []byte) (int, error) {
	n := min(w.remaining, len(p))
	w.remaining -= n
	return n, nil
}
