// Package testledger opens isolated in-memory KV ledgers for tests.
package testledger

import (
	"context"
	"github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

func Open(d storage.KVDeps) (*storage.KVStore, error) { return OpenWithConfig(storage.KVConfig{}, d) }
func OpenWithConfig(c storage.KVConfig, d storage.KVDeps) (*storage.KVStore, error) {
	d.Backend = backend.NewMemory()
	s, err := storage.NewKV(c, d)
	if err != nil {
		return nil, err
	}
	if err := s.Start(context.Background()); err != nil {
		return nil, err
	}
	return s, nil
}
