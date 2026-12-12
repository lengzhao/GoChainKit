package storage

import (
	"context"
	"fmt"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/core"
	work "github.com/lengzhao/GoChainKit/protocol/work"
)

func resolvePolicy(d Deps) (chaincap.BranchPolicy, error) {
	policy := d.Policy
	if policy == nil {
		if p, ok := d.Protocol.(chaincap.BranchPolicy); ok {
			policy = p
		} else if p, ok := d.Protocol.(consensuscap.WorkProtocol); ok {
			policy, _ = work.New(p)
		}
	}
	if policy == nil {
		return nil, nil
	}
	if _, ok := d.Protocol.(chaincap.BranchProtocol); !ok {
		return nil, fmt.Errorf("branch policy requires single-parent branch capability")
	}
	if policy.PolicyID() == "" {
		return nil, fmt.Errorf("empty branch policy identity")
	}
	if e := core.RequireCompatible(d.Protocol.Protocol(), policy); e != nil {
		return nil, e
	}
	return policy, nil
}

// readOnlyHistory intentionally hides concrete ledger mutation and lifecycle APIs.
type readOnlyHistory struct{ core.ChainStore }
type genesisHistory struct {
	body *bodyAccess
	p    chaincap.BranchProtocol
	b    core.Block
}

func (v genesisHistory) Protocol() core.ProtocolDescriptor         { return v.p.Protocol() }
func (v genesisHistory) Head(ctx context.Context) (core.ID, error) { return v.b.ID(), ctx.Err() }
func (v genesisHistory) Block(ctx context.Context, id core.ID) (core.Block, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if id != v.b.ID() {
		return nil, core.ErrNotFound
	}
	data, e := v.p.EncodeBlock(v.b)
	if e != nil {
		return nil, e
	}
	return decodeAvailableBlock(ctx, v.p, data, v.b.ID(), v.body)
}
func (v genesisHistory) Receipt(ctx context.Context, _ core.ID) (core.Receipt, error) {
	if e := ctx.Err(); e != nil {
		return core.Receipt{}, e
	}
	return core.Receipt{}, core.ErrNotFound
}
