package neighbor

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	storagecap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

const (
	nsHeaders = "neighbor/headers/v1"
	nsLists   = "neighbor/lists/v1"
	// maxCachedLists bounds the in-memory list cache in front of an archive.
	maxCachedLists = 4096
)

// Store is the local NeighborStore: verified headers and verified complete
// lists keyed by (shard, block ID[, next hop]), cached in memory and archived
// in an optional database. Only data that passed verification is written, so
// an archive can be replayed with the network down and served to peers.
type Store struct {
	db    storagecap.Database
	mu    sync.Mutex
	lists map[listKey][][]byte
}

type listKey struct {
	shard   uint64
	id      core.ID
	nextHop uint64
}

// NewStore wraps db (nil keeps everything in memory only).
func NewStore(ctx context.Context, db storagecap.Database) (*Store, error) {
	s := &Store{db: db, lists: map[listKey][][]byte{}}
	if db == nil {
		return s, nil
	}
	e := db.Update(ctx, func(w storagecap.Writer) error {
		for _, ns := range []string{nsHeaders, nsLists} {
			ok, e := w.HasNamespace(ns)
			if e != nil {
				return e
			}
			if !ok {
				if e := w.CreateNamespace(ns); e != nil {
					return e
				}
			}
		}
		return nil
	})
	return s, e
}

func headerKey(shard uint64, id core.ID) []byte {
	return append(binary.BigEndian.AppendUint64(nil, shard), id...)
}

func listDBKey(k listKey) []byte {
	out := binary.BigEndian.AppendUint64(nil, k.shard)
	out = binary.BigEndian.AppendUint32(out, uint32(len(k.id)))
	out = append(out, k.id...)
	return binary.BigEndian.AppendUint64(out, k.nextHop)
}

// encodeList is u32 count ‖ (u32 len ‖ item)*.
func encodeList(items [][]byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(items)))
	for _, it := range items {
		out = binary.BigEndian.AppendUint32(out, uint32(len(it)))
		out = append(out, it...)
	}
	return out
}

func decodeList(data []byte) ([][]byte, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("neighbor archive: short list")
	}
	n := binary.BigEndian.Uint32(data)
	data = data[4:]
	items := make([][]byte, 0, min(n, 1<<16))
	for range n {
		if len(data) < 4 || uint64(binary.BigEndian.Uint32(data)) > uint64(len(data)-4) {
			return nil, fmt.Errorf("neighbor archive: truncated list")
		}
		l := binary.BigEndian.Uint32(data)
		items = append(items, append([]byte{}, data[4:4+l]...))
		data = data[4+l:]
	}
	if len(data) != 0 {
		return nil, fmt.Errorf("neighbor archive: trailing list bytes")
	}
	return items, nil
}

func (s *Store) putHeader(ctx context.Context, h Header) error {
	if s.db == nil {
		return nil
	}
	return s.db.Update(ctx, func(w storagecap.Writer) error { return w.Put(nsHeaders, headerKey(h.Shard, h.ID), h.Raw) })
}

// headers returns the archived raw headers of shard.
func (s *Store) headers(ctx context.Context, shard uint64) ([][]byte, error) {
	if s.db == nil {
		return nil, nil
	}
	var out [][]byte
	e := s.db.View(ctx, func(r storagecap.Reader) error {
		return r.Scan(nsHeaders, binary.BigEndian.AppendUint64(nil, shard), func(_, v []byte) error {
			out = append(out, v)
			return nil
		})
	})
	return out, e
}

func (s *Store) putList(ctx context.Context, k listKey, items [][]byte) error {
	s.mu.Lock()
	if s.db != nil && len(s.lists) >= maxCachedLists {
		for old := range s.lists { // the archive keeps evicted lists
			delete(s.lists, old)
			break
		}
	}
	s.lists[k] = items
	s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	return s.db.Update(ctx, func(w storagecap.Writer) error { return w.Put(nsLists, listDBKey(k), encodeList(items)) })
}

// list returns a cached or archived list; found is false when neither has it.
// Archived lists were verified before they were written; callers verify again
// against the header before use, so a tampered archive is caught too.
func (s *Store) list(ctx context.Context, k listKey) (items [][]byte, found bool, err error) {
	s.mu.Lock()
	items, found = s.lists[k]
	s.mu.Unlock()
	if found || s.db == nil {
		return items, found, nil
	}
	var raw []byte
	err = s.db.View(ctx, func(r storagecap.Reader) error {
		v, e := r.Get(nsLists, listDBKey(k))
		raw = v
		return e
	})
	if errors.Is(err, storagecap.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	items, err = decodeList(raw)
	return items, err == nil, err
}

func (s *Store) dropList(k listKey) {
	s.mu.Lock()
	delete(s.lists, k)
	s.mu.Unlock()
}
