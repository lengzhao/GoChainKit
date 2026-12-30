package main

import (
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/vm/cap/abi"
)

func TestOfflineABI(t *testing.T) {
	if abi.SchemaVersion != 3 {
		t.Skip("requires V05")
	}
	dir := t.TempDir()
	source := "../../contract/compiler/testdata/counter.contract"
	preview, record, out := filepath.Join(dir, "preview"), filepath.Join(dir, "record"), filepath.Join(dir, "out")
	runCLI := func(args ...string) error { return runAccount(args, io.Discard, bytes.NewReader(nil)) }
	if err := runCLI("preview", "--source", source, "--out", preview); err != nil {
		t.Fatal(err)
	}
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	src, raw := read(source), read(preview)
	s, h := sha256.Sum256(src), sha256.Sum256(raw)
	export := func() error {
		data, err := wirecodec.Marshal([]any{1, src, s[:], s[:], s[:], "0123456789abcdef0123456789abcdef", s[:], 1, 30, 31, []any{1, s[:], raw, h[:], s[:], s[:]}})
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(record, data, 0600); err != nil {
			t.Fatal(err)
		}
		return runCLI("export-abi", "--record", record, "--out", out)
	}
	h[0] ^= 1
	if export() == nil {
		t.Fatal("accepted wrong hash")
	}
	h[0] ^= 1
	if err := export(); err != nil {
		t.Fatal(err)
	}
	if export() == nil || !bytes.Equal(raw, read(out)) {
		t.Fatal("overwrite or ABI mismatch")
	}
}
