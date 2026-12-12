// Package work implements cumulative proof-of-work chain choice. The score is
// the big-endian sum of block work along the branch; there is no finality.
package work

import (
	"context"
	"fmt"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/core"
	"math/big"
)

// ID is stored in ledgers that use this policy; changing its semantics requires
// a new identifier.
const ID = "cumulative-work/v1"

// Policy implements chain.BranchPolicy over a WorkProtocol.
type Policy struct{ p consensuscap.WorkProtocol }

func New(p consensuscap.WorkProtocol) (Policy, error) {
	if p == nil {
		return Policy{}, fmt.Errorf("work policy: protocol required")
	}
	return Policy{p}, nil
}
func (p Policy) Protocol() core.ProtocolDescriptor { return p.p.Protocol() }
func (p Policy) PolicyID() string                  { return ID }

// Score adds the block's work to its parent's score. Genesis must carry zero
// work and every other block positive work.
func (p Policy) Score(ctx context.Context, _ core.ChainStore, b core.Block, parent []byte) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	w, e := p.p.Work(b)
	if e != nil {
		return nil, e
	}
	link, e := p.p.Parent(b)
	if e != nil {
		return nil, e
	}
	if w == nil || w.Sign() < 0 || link != "" && w.Sign() == 0 || link == "" && w.Sign() != 0 {
		return nil, fmt.Errorf("invalid block work")
	}
	return new(big.Int).Add(new(big.Int).SetBytes(parent), w).Bytes(), nil
}

// Prefer switches only on strictly greater cumulative work; ties keep the head.
func (p Policy) Prefer(ctx context.Context, _ core.ChainStore, _, _ core.Block, a, b []byte) (bool, error) {
	return new(big.Int).SetBytes(b).Cmp(new(big.Int).SetBytes(a)) > 0, ctx.Err()
}
func (p Policy) Finalized(ctx context.Context, _ core.ChainStore, _ core.Block) (core.ID, error) {
	return "", ctx.Err()
}

// AllowsSideBranchPruning declares that cumulative-work choice never reads
// history (cap/chain.SideBranchPruning).
func (Policy) AllowsSideBranchPruning() bool { return true }
