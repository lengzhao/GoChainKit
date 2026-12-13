package storage

import (
	"container/list"
	"context"
	"errors"
	"sync"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/internal/statetree"
)

// DefaultNodeCacheBytes bounds the decoded-node cache per ledger.
const DefaultNodeCacheBytes = 64 << 20

// nodeStore reads state-tree nodes from the "nodes" namespace. Nodes are
// immutable and content addressed, so a process-wide LRU needs no invalidation
// and reads stay consistent across concurrent commits. The statetree package
// verifies each node's hash on load, so cached bytes are checked as well.
type nodeStore struct {
	db    func() (capstorage.Database, error)
	mu    sync.Mutex
	limit int
	size  int
	order *list.List
	items map[statetree.NodeID]*list.Element
}
type cached struct {
	id  statetree.NodeID
	enc []byte
}

func newNodeStore(limit int, db func() (capstorage.Database, error)) *nodeStore {
	return &nodeStore{db: db, limit: limit, order: list.New(), items: map[statetree.NodeID]*list.Element{}}
}

func (s *nodeStore) Node(ctx context.Context, id statetree.NodeID) ([]byte, error) {
	if enc, ok := s.lookup(id); ok {
		return enc, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	var enc []byte
	err = db.View(ctx, func(tx capstorage.Reader) error {
		v, err := tx.Get("nodes", id[:])
		enc = v
		return err
	})
	if errors.Is(err, capstorage.ErrNotFound) {
		return nil, statetree.ErrMissing
	}
	if err != nil {
		return nil, err
	}
	s.add(id, enc)
	return enc, nil
}
func (s *nodeStore) lookup(id statetree.NodeID) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.items[id]
	if !ok {
		return nil, false
	}
	s.order.MoveToFront(e)
	return e.Value.(cached).enc, true
}

// add caches nodes after they are durably committed or read back.
func (s *nodeStore) add(id statetree.NodeID, enc []byte) {
	if s.limit <= 0 || len(enc) > s.limit {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; ok {
		return
	}
	s.items[id] = s.order.PushFront(cached{id, enc})
	s.size += len(enc)
	for s.size > s.limit {
		last := s.order.Back()
		c := last.Value.(cached)
		s.order.Remove(last)
		delete(s.items, c.id)
		s.size -= len(c.enc)
	}
}

// overlayStore lets an uncommitted change set read its own new nodes, e.g.
// when validating a prepared state before it is written.
type overlayStore struct {
	base  statetree.Store
	nodes map[statetree.NodeID][]byte
}

func (o overlayStore) Node(ctx context.Context, id statetree.NodeID) ([]byte, error) {
	if enc, ok := o.nodes[id]; ok {
		return enc, nil
	}
	return o.base.Node(ctx, id)
}

// putNodes writes new nodes inside a ledger transaction.
func putNodes(tx capstorage.Writer, nodes map[statetree.NodeID][]byte) error {
	for id, enc := range nodes {
		if err := tx.Put("nodes", id[:], enc); err != nil {
			return err
		}
	}
	return nil
}
