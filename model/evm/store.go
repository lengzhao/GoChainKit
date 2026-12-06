package evm

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/lengzhao/GoChainKit/core"
)

// lazyStore is the native key/value database seen by geth. Local writes and
// deletions stay in memory; every other read falls through by key to the
// parent snapshot under dbPrefix. Execution therefore loads only the trie
// nodes and code it touches instead of materializing the whole namespace.
//
// geth's rawdb helpers often discard read errors and treat them as "absent",
// which would silently diverge consensus. Parent faults are therefore kept
// sticky in err and surfaced by the session before any result is published.
//
// The store is confined to one session; ctx is the session's request context.
type lazyStore struct {
	ctx     context.Context
	parent  core.StateReader
	mu      sync.Mutex
	local   *memorydb.Database
	deleted map[string]bool
	cache   map[string][]byte // parent values; nil value records absence
	err     error
}

var errNotFound = errors.New("not found") // matches memorydb's message

func newLazyStore(ctx context.Context, parent core.StateReader) *lazyStore {
	return &lazyStore{ctx: ctx, parent: parent, local: memorydb.New(), deleted: map[string]bool{}, cache: map[string][]byte{}}
}

// parentGet returns the parent value of a native key and whether it exists.
func (s *lazyStore) parentGet(key []byte) ([]byte, bool, error) {
	k := string(key)
	s.mu.Lock()
	v, cached := s.cache[k]
	s.mu.Unlock()
	if cached {
		return v, v != nil, nil
	}
	if s.parent == nil {
		return nil, false, nil
	}
	v, err := s.parent.Get(s.ctx, []byte(dbPrefix+k))
	s.mu.Lock()
	defer s.mu.Unlock()
	if errors.Is(err, core.ErrNotFound) {
		s.cache[k] = nil
		return nil, false, nil
	}
	if err != nil {
		if s.err == nil {
			s.err = err
		}
		return nil, false, err
	}
	if v == nil {
		v = []byte{}
	}
	s.cache[k] = v
	return v, true, nil
}
func (s *lazyStore) fault() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
func (s *lazyStore) Has(key []byte) (bool, error) {
	if ok, _ := s.local.Has(key); ok {
		return true, nil
	}
	if s.isDeleted(key) {
		return false, nil
	}
	_, ok, err := s.parentGet(key)
	return ok, err
}
func (s *lazyStore) Get(key []byte) ([]byte, error) {
	if v, err := s.local.Get(key); err == nil {
		return v, nil
	}
	if s.isDeleted(key) {
		return nil, errNotFound
	}
	v, ok, err := s.parentGet(key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotFound
	}
	return bytes.Clone(v), nil
}
func (s *lazyStore) isDeleted(key []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleted[string(key)]
}
func (s *lazyStore) Put(key, value []byte) error {
	s.mu.Lock()
	delete(s.deleted, string(key))
	s.mu.Unlock()
	return s.local.Put(key, value)
}
func (s *lazyStore) Delete(key []byte) error {
	s.mu.Lock()
	s.deleted[string(key)] = true
	s.mu.Unlock()
	return s.local.Delete(key)
}

// merged materializes the merged view under prefix (keys >= start). It costs
// O(entries under prefix); geth's hash scheme does not iterate during
// execution, so this only serves completeness of the ethdb contract.
func (s *lazyStore) merged(prefix, start []byte) (*memorydb.Database, error) {
	out := memorydb.New()
	if s.parent != nil {
		err := s.parent.Scan(s.ctx, []byte(dbPrefix+string(prefix)), func(k, v []byte) error {
			native := k[len(dbPrefix):]
			if bytes.Compare(native, start) < 0 || s.isDeleted(native) {
				return nil
			}
			return out.Put(native, v)
		})
		if err != nil {
			return nil, err
		}
	}
	it := s.local.NewIterator(prefix, start)
	defer it.Release()
	for it.Next() {
		if err := out.Put(it.Key(), it.Value()); err != nil {
			return nil, err
		}
	}
	return out, it.Error()
}
func (s *lazyStore) DeleteRange(start, end []byte) error {
	view, err := s.merged(nil, start)
	if err != nil {
		return err
	}
	it := view.NewIterator(nil, start)
	defer it.Release()
	for it.Next() {
		if bytes.Compare(it.Key(), end) >= 0 {
			break
		}
		if err := s.Delete(bytes.Clone(it.Key())); err != nil {
			return err
		}
	}
	return it.Error()
}
func (s *lazyStore) NewIterator(prefix, start []byte) ethdb.Iterator {
	view, err := s.merged(prefix, append(bytes.Clone(prefix), start...))
	if err != nil {
		return &failedIterator{err: err}
	}
	return view.NewIterator(prefix, start)
}
func (s *lazyStore) NewBatch() ethdb.Batch            { return &lazyBatch{store: s} }
func (s *lazyStore) NewBatchWithSize(int) ethdb.Batch { return &lazyBatch{store: s} }
func (s *lazyStore) Stat() (string, error)            { return "", nil }
func (s *lazyStore) Compact([]byte, []byte) error     { return nil }
func (s *lazyStore) SyncKeyValue() error              { return nil }
func (s *lazyStore) Close() error                     { return s.local.Close() }
func (s *lazyStore) localWrites() map[string][]byte {
	out := map[string][]byte{}
	it := s.local.NewIterator(nil, nil)
	defer it.Release()
	for it.Next() {
		out[string(it.Key())] = bytes.Clone(it.Value())
	}
	return out
}
func (s *lazyStore) localDeletes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.deleted))
	for k := range s.deleted {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// lazyBatch records operations and replays them through the store, so batch
// deletions are tracked exactly like direct ones.
type lazyBatch struct {
	store *lazyStore
	ops   []batchOp
	size  int
}
type batchOp struct {
	key, value  []byte
	del, ranged bool
}

func (b *lazyBatch) Put(key, value []byte) error {
	b.ops = append(b.ops, batchOp{key: bytes.Clone(key), value: bytes.Clone(value)})
	b.size += len(key) + len(value)
	return nil
}
func (b *lazyBatch) Delete(key []byte) error {
	b.ops = append(b.ops, batchOp{key: bytes.Clone(key), del: true})
	b.size += len(key)
	return nil
}
func (b *lazyBatch) DeleteRange(start, end []byte) error {
	b.ops = append(b.ops, batchOp{key: bytes.Clone(start), value: bytes.Clone(end), ranged: true})
	b.size += len(start) + len(end)
	return nil
}
func (b *lazyBatch) ValueSize() int { return b.size }
func (b *lazyBatch) Write() error   { return b.Replay(b.store) }
func (b *lazyBatch) Reset()         { b.ops, b.size = nil, 0 }
func (b *lazyBatch) Close()         { b.Reset() }
func (b *lazyBatch) Replay(w ethdb.KeyValueWriter) error {
	for _, op := range b.ops {
		var err error
		if op.ranged {
			deleter, ok := w.(ethdb.KeyValueRangeDeleter)
			if !ok {
				return errors.New("evm: replay target cannot delete ranges")
			}
			err = deleter.DeleteRange(op.key, op.value)
		} else if op.del {
			err = w.Delete(op.key)
		} else {
			err = w.Put(op.key, op.value)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type failedIterator struct{ err error }

func (*failedIterator) Next() bool     { return false }
func (i *failedIterator) Error() error { return i.err }
func (*failedIterator) Key() []byte    { return nil }
func (*failedIterator) Value() []byte  { return nil }
func (*failedIterator) Release()       {}

var _ ethdb.KeyValueStore = (*lazyStore)(nil)
