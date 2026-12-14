package poa

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"os"
	"path/filepath"
)

// durable is a small JSON record replaced atomically: write a temporary file,
// fsync it, rename over the target and fsync the directory. A record that
// returned from store survives a crash; a crash before rename keeps the old one.
type durable struct{ path string }

func (d durable) load(out any) (bool, error) {
	if d.path == "" {
		return false, nil
	}
	raw, e := os.ReadFile(d.path)
	if errors.Is(e, os.ErrNotExist) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if e = jsoncodec.Strict(raw, out); e != nil {
		return false, fmt.Errorf("%s: %w", d.path, e)
	}
	return true, nil
}

func (d durable) store(v any) error {
	if d.path == "" {
		return nil
	}
	raw, e := json.Marshal(v)
	if e != nil {
		return e
	}
	dir := filepath.Dir(d.path)
	if e = os.MkdirAll(dir, 0o700); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, filepath.Base(d.path)+".tmp-*")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, e = f.Write(raw); e == nil {
		e = f.Sync()
	}
	if c := f.Close(); e == nil {
		e = c
	}
	if e != nil {
		return e
	}
	if e = os.Rename(tmp, d.path); e != nil {
		return e
	}
	dh, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer dh.Close()
	return dh.Sync()
}
