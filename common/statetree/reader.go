package statetree

import (
	"context"

	"github.com/lengzhao/GoChainKit/core"
)

// Reader is a core.StateReader over one immutable tree version. It holds only
// the root ID, so it stays isolated however the ledger head moves; every read
// goes through the Store. Commitment is the protocol's state commitment for
// this version, reported by Root; it is independent of TreeRoot.
type Reader struct {
	store      Store
	root       NodeID
	commitment core.Commitment
}

func NewReader(store Store, root NodeID, commitment core.Commitment) *Reader {
	return &Reader{store: store, root: root, commitment: commitment}
}
func (r *Reader) Get(ctx context.Context, key []byte) ([]byte, error) {
	v, ok, err := Get(ctx, r.store, r.root, key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, core.ErrNotFound
	}
	return v, nil
}
func (r *Reader) Scan(ctx context.Context, prefix []byte, fn func(key, value []byte) error) error {
	return Scan(ctx, r.store, r.root, prefix, fn)
}
func (r *Reader) Root() core.Commitment { return r.commitment }
func (r *Reader) Close() error          { return nil }

// TreeRoot exposes the structural root for incremental consumers.
func (r *Reader) TreeRoot() NodeID { return r.root }

var _ core.StateReader = (*Reader)(nil)

// TreeStore exposes the node source so incremental consumers can extend this
// version without materializing it.
func (r *Reader) TreeStore() Store { return r.store }

// Source is implemented by state readers backed by a state tree.
type Source interface {
	TreeRoot() NodeID
	TreeStore() Store
}

// Commit returns the state-tree root of base with the change set applied. A
// nil base is the empty state. When base is a tree-backed reader (Source) only
// the changed paths are rebuilt: O(changes × depth). Any other reader is
// materialized and rebuilt (O(state)); both give the same root because the
// tree shape depends only on the key set. Created nodes are discarded; the
// ledger persists its own copy when committing.
func Commit(ctx context.Context, base core.StateReader, writes map[string][]byte, deletes []string) (NodeID, error) {
	if base == nil {
		root, _, err := Apply(ctx, MapStore{}, EmptyRoot, writes, deletes)
		return root, err
	}
	if src, ok := base.(Source); ok {
		root, _, err := Apply(ctx, src.TreeStore(), src.TreeRoot(), writes, deletes)
		return root, err
	}
	state, err := core.MaterializeState(ctx, base, writes, deletes)
	if err != nil {
		return EmptyRoot, err
	}
	root, _, err := Apply(ctx, MapStore{}, EmptyRoot, state, nil)
	return root, err
}
