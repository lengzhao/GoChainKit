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
