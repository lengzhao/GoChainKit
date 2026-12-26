package batchbft

import (
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

type slotRule interface {
	composed.SlotClock
	PlaceholderBlocks() bool
	MembershipID() core.ID
}
type verifier struct {
	References
	p        composed.DecisionProtocol
	rule     slotRule
	deps     ChoiceDeps
	platform [32]byte
	shard    uint64
	binding  core.ID
	schedule schedule
	layout   *shard.Layout
}

func (c *Choice) BindDecisions(p composed.DecisionProtocol, r composed.Rule, l *shard.Layout, binding core.ID) (chain.DecisionVerifier, error) {
	rule, ok := r.(slotRule)
	if !ok || !rule.PlaceholderBlocks() || rule.MembershipID() != c.deps.Members.Identity() || l == nil {
		return nil, errors.New("BatchBFT requires matching rotating membership, empty blocks and shard layout")
	}
	if err := c.cfg.Validate(l.Delay); err != nil {
		return nil, err
	}
	s := schedule{ChoiceConfig: c.cfg}
	if l.Start(l.Shard) != 0 {
		s.handoff = 2 * l.Delay
		startup, ok := r.(interface{ StartupPlaceholder(uint64) bool })
		_, hasReader := c.deps.References.(shard.FinalizedRosterReader)
		if !ok || !startup.StartupPlaceholder(s.handoff) || startup.StartupPlaceholder(s.handoff+1) || !hasReader || len(l.Authorization(l.Shard)) != 32 || len(l.ParentBlock(l.Shard)) != 32 || l.Start(l.Shard) < l.Delay || l.Start(l.Shard)-l.Delay < l.Start(l.Shard>>1) {
			return nil, errors.New("missing BatchBFT startup authorization")
		}
	}
	for d := range shard.Directions {
		id, ok := shard.Neighbor(l.Shard, d)
		if !ok {
			continue
		}
		if start, exists := l.Activation(id); exists && (start != 0 && len(l.Authorization(id)) != 32 || capability.IsNil(c.deps.References)) {
			return nil, fmt.Errorf("BatchBFT requires authorized neighbor %d and finality verification", id)
		}
	}
	return &verifier{c, p, rule, c.deps, l.Platform, l.Shard, binding, s, l}, nil
}
