package api

import (
	"context"
	"fmt"
	"reflect"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/cap/query"
	"github.com/lengzhao/GoChainKit/core"
)

// Bound identifies the protocol and exact ledger served by a query endpoint.
type Bound interface {
	core.ProtocolBound
	core.LedgerBound
}

// Snapshots returns the resolved block ID and a caller-owned snapshot.
type Snapshots interface {
	Bound
	Snapshot(context.Context, core.ID) (core.ID, core.StateReader, error)
}

type BlockSnapshots interface {
	Snapshots
	Block(context.Context, core.ID) (BlockView, error)
}

// PublicQuery is the service surface consumed by the standard HTTP routes.
type PublicQuery interface {
	Bound
	SubmitEncoded(context.Context, []byte) (query.Admission, error)
	Head(context.Context) (HeadView, error)
	Block(context.Context, core.ID) (BlockView, error)
	Transaction(context.Context, core.ID) (TransactionView, error)
	Receipt(context.Context, core.ID) (ReceiptView, error)
}

// ResolveReader selects an explicit protocol-bound view or the active engine.
// An explicit adapter must translate the outer snapshot's namespace itself.
// Never fall back after a bad binding or construct a second model instance.
func ResolveReader[T any](q Bound, protocol core.ProtocolBound, reader core.ProtocolBound) (T, error) {
	var zero T
	if capability.IsNil(q) || capability.IsNil(protocol) {
		return zero, fmt.Errorf("protocol and query required")
	}
	if err := core.RequireCompatible(q.Protocol(), protocol); err != nil {
		return zero, err
	}
	var source any
	if reader != nil {
		if capability.IsNil(reader) {
			return zero, fmt.Errorf("nil query reader")
		}
		if err := core.RequireCompatible(q.Protocol(), reader); err != nil {
			return zero, err
		}
		if owner, ok := reader.(core.LedgerBound); ok && (owner.LedgerID() == nil || owner.LedgerID() != q.LedgerID()) {
			return zero, core.ErrLedgerMismatch
		}
		source = reader
	} else if provider, ok := protocol.(model.Provider); ok {
		source = provider.ExecutionModel()
	}
	r, ok := source.(T)
	if !ok || capability.IsNil(r) {
		return zero, fmt.Errorf("query requires %v on an explicit reader or active model", reflect.TypeFor[T]())
	}
	return r, nil
}

// ReceiptHistory reads a head and its immutable receipt ancestry from one owner.
type ReceiptHistory interface {
	HeadID(context.Context) (core.ID, error)
	query.BlockReceipts
}

// HistoryProvider returns nil when the backing ledger has no receipt history.
type HistoryProvider interface{ ReceiptHistory() ReceiptHistory }

// QueryProtocol constructs the execution context at a specific snapshot.
type QueryProtocol interface {
	model.QueryContextProvider
	core.BlockDecoder
}

// AnchoredHistory fixes Head at the snapshot and checks both the view ID and
// decoded block ID before exposing a block to the model.
type AnchoredHistory struct {
	Query   BlockSnapshots
	Decoder core.BlockDecoder
	Anchor  core.ID
}

func (h AnchoredHistory) Protocol() core.ProtocolDescriptor         { return h.Query.Protocol() }
func (h AnchoredHistory) Head(ctx context.Context) (core.ID, error) { return h.Anchor, ctx.Err() }
func (h AnchoredHistory) Block(ctx context.Context, id core.ID) (core.Block, error) {
	view, err := h.Query.Block(ctx, id)
	if err != nil {
		return nil, err
	}
	if id == "" || view.ID != id {
		return nil, fmt.Errorf("query block identity mismatch")
	}
	b, err := h.Decoder.DecodeBlock(view.Data)
	if err != nil {
		return nil, err
	}
	if capability.IsNil(b) || b.ID() != id {
		return nil, fmt.Errorf("decoded block identity mismatch")
	}
	return b, nil
}
