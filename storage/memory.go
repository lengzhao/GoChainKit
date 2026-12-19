package storage

import (
	"context"

	bodycap "github.com/lengzhao/GoChainKit/cap/body"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/query"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/pluginkit"
)

type MemoryConfig struct {
	// SideBranches bounds stored non-canonical blocks, as for storage/kv.
	SideBranches SideBranchConfig `json:"sideBranches,omitempty"`
}
type Deps struct {
	Archive      bodycap.TransactionArchive `json:"archive,omitempty"`
	Materializer bodycap.Materializer       `json:"materializer,omitempty"`
	Protocol     core.LedgerProtocol        `json:"protocol"`
	Policy       chaincap.BranchPolicy      `json:"policy,omitempty"`
}

// MemoryStore is an ephemeral ledger: a KVStore over a private in-memory
// backend, opened during construction. It has the same commit, branch and
// recovery rules as storage/kv because it is the same implementation. It
// intentionally exposes no Start/Stop, so runners treat it as an always-ready
// ledger; its memory is released with the value.
type MemoryStore struct{ kv *KVStore }

func init() { pluginkit.Register("storage/memory", NewMemory) }
func NewMemory(c MemoryConfig, d Deps) (*MemoryStore, error) {
	kv, e := NewKV(KVConfig{SideBranches: c.SideBranches}, KVDeps{Archive: d.Archive, Materializer: d.Materializer, Protocol: d.Protocol, Policy: d.Policy, Backend: backend.NewMemory()})
	if e != nil {
		return nil, e
	}
	if e = kv.Start(context.Background()); e != nil {
		return nil, e
	}
	return &MemoryStore{kv}, nil
}
func (s *MemoryStore) Protocol() core.ProtocolDescriptor { return s.kv.Protocol() }
func (s *MemoryStore) LedgerID() *core.LedgerIdentity    { return s.kv.LedgerID() }
func (s *MemoryStore) Head(ctx context.Context) (core.ID, error) {
	return s.kv.Head(ctx)
}
func (s *MemoryStore) Block(ctx context.Context, id core.ID) (core.Block, error) {
	return s.kv.Block(ctx, id)
}
func (s *MemoryStore) Receipt(ctx context.Context, id core.ID) (core.Receipt, error) {
	return s.kv.Receipt(ctx, id)
}
func (s *MemoryStore) Transaction(ctx context.Context, id core.ID) (core.ConfirmedTransaction, error) {
	return s.kv.Transaction(ctx, id)
}
func (s *MemoryStore) Snapshot(ctx context.Context, id core.ID) (core.StateReader, error) {
	return s.kv.Snapshot(ctx, id)
}
func (s *MemoryStore) Commit(ctx context.Context, parent core.ID, b core.Block, r core.ExecutionResult) error {
	return s.kv.Commit(ctx, parent, b, r)
}
func (s *MemoryStore) Import(ctx context.Context, parent core.ID, b core.Block, r core.ExecutionResult) (chaincap.BranchChange, error) {
	return s.kv.Import(ctx, parent, b, r)
}

// AdmitBranch applies the same side-branch admission as the persistent KV ledger.
func (s *MemoryStore) AdmitBranch(ctx context.Context, parent core.ID, b core.Block) error {
	return s.kv.AdmitBranch(ctx, parent, b)
}

// Prune applies the same retention policy as the persistent KV ledger.
func (s *MemoryStore) Prune(ctx context.Context, retain uint64) error {
	return s.kv.Prune(ctx, retain)
}

// LedgerHeight and AncestorAt answer ancestry from the canonical height index.
func (s *MemoryStore) LedgerHeight(ctx context.Context, id core.ID) (uint64, error) {
	return s.kv.LedgerHeight(ctx, id)
}
func (s *MemoryStore) AncestorAt(ctx context.Context, anchor core.ID, h uint64) (core.ID, error) {
	return s.kv.AncestorAt(ctx, anchor, h)
}
func (s *MemoryStore) Confirmation(ctx context.Context, id core.ID) (query.Confirmation, error) {
	return s.kv.Confirmation(ctx, id)
}

var (
	_ core.Ledger                  = (*MemoryStore)(nil)
	_ chaincap.BranchLedger        = (*MemoryStore)(nil)
	_ chaincap.SideBranchAdmission = (*MemoryStore)(nil)
	_ chaincap.SideBranchAdmission = (*KVStore)(nil)
	_ query.ConfirmationReader     = (*MemoryStore)(nil)
	_ chaincap.AncestorIndex       = (*MemoryStore)(nil)
)

func (s *MemoryStore) ReceiptBlock(ctx context.Context, id core.ID) (core.ID, []core.Receipt, error) {
	return s.kv.ReceiptBlock(ctx, id)
}
