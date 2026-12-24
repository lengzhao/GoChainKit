package composed

import (
	"context"

	"github.com/lengzhao/GoChainKit/cap/chain"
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

func (p *Protocol) checkReferences(ctx context.Context, b core.Block) error {
	if p.decisions == nil {
		return nil
	}
	refs, err := p.BranchReferences(b)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if err = p.choice.(DecisionChoice).CheckReference(ctx, ref); err != nil {
			return err
		}
	}
	return nil
}
