package composed

import (
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// DecisionChoice opts a chain into independent finality. Like the rule, its
// identity enters the genesis binding. One choice can serve several chains.
type DecisionChoice interface {
	Choice
	BindDecisions(DecisionProtocol, Rule, *shard.Layout, core.ID) (chain.DecisionVerifier, error)
	CheckReference(context.Context, chain.BranchReference) error
}

type DecisionProtocol interface {
	HistoryExecutor
	core.BlockEncoder
	core.BlockDecoder
	core.BlockValidator
	Parent(core.Block) (core.ID, error)
}

func (p *Protocol) DecisionVerifier() chain.DecisionVerifier { return p.decisions }

func (p *Protocol) checkReferences(ctx context.Context, h Header) error {
	if p.decisions == nil {
		return nil
	}
	refs, err := p.branchReferences(h)
	if err != nil {
		return err
	}
	var waiting error
	for _, ref := range refs {
		if err = p.choice.(DecisionChoice).CheckReference(ctx, ref); err != nil {
			// Missing proof on one edge cannot hide a conflict on another.
			if replication.OnlyExpected(err, func(e error) bool { return e == chain.ErrDependency }) {
				waiting = fmt.Errorf("%w: %w", shard.ErrUnavailable, err)
				continue
			}
			return err
		}
	}
	return waiting
}
