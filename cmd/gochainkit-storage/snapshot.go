package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/lengzhao/GoChainKit/node/assembly"
	"github.com/lengzhao/pluginkit/build"
)

// backup never opens the live Bolt database; the owning node supplies a view.
func backup(ctx context.Context, socket, path string, out io.Writer) error {
	if !filepath.IsAbs(socket) {
		return errors.New("socket path must be absolute")
	}
	if _, err := os.Lstat(path); err == nil {
		return errors.New("output already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".gck-backup-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	tr := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 30 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("snapshot redirect refused") }}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/v1/snapshot", nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return fmt.Errorf("snapshot server returned HTTP %d", response.StatusCode)
	}
	if _, err := io.Copy(f, response.Body); err != nil {
		return err
	}
	// Verify the transfer's checksum before publication, even if a server returned
	// a clean HTTP EOF for an incomplete or damaged archive.
	n, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if n < 40 {
		return errors.New("truncated snapshot")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	hash := sha256.New()
	if _, err := io.CopyN(hash, f, n-sha256.Size); err != nil {
		return err
	}
	checksum := make([]byte, sha256.Size)
	if _, err := io.ReadFull(f, checksum); err != nil {
		return err
	}
	if !bytes.Equal(hash.Sum(nil), checksum) {
		return errors.New("snapshot checksum mismatch")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Link(f.Name(), path); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "snapshot exported to %s\n", path)
	return err
}

type restorer interface {
	RestoreSnapshot(context.Context, io.Reader, string) error
}

func restore(ctx context.Context, config, ledgerID, input, dest string, out io.Writer) error {
	cfgFile, err := os.Open(config)
	if err != nil {
		return err
	}
	cfg, err := assembly.Decode(cfgFile)
	if err := errors.Join(err, cfgFile.Close()); err != nil {
		return err
	}
	ledger, _, err := build.Build[restorer](ctx, cfg.Plugins, ledgerID)
	if err != nil {
		return fmt.Errorf("building ledger: %w", err)
	}
	f, err := os.Open(input)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := ledger.RestoreSnapshot(ctx, f, dest); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "snapshot restored and verified: %s\n", dest)
	return err
}
