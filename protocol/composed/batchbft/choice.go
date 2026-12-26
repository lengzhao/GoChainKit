package batchbft

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/lengzhao/GoChainKit/protocol/composed/batchbft/timing"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/pluginkit"
)

type BaseChoice interface {
	composed.Choice
	composed.PlaceholderChoice
}

// References must prove coverage of the exact ID, not just a height.
type References = chain.ReferenceChecker
type ChoiceDeps struct {
	Base       BaseChoice         `json:"base"`
	Members    validator.Provider `json:"members"`
	Verifier   Verifier           `json:"verifier"`
	References References         `json:"references,omitempty"`
}

type Choice struct {
	BaseChoice
	deps ChoiceDeps
	cfg  ChoiceConfig
}

type ChoiceConfig = timing.Config

func init() { pluginkit.Register("protocol/composed/batchbft/choice", NewChoice) }

func NewChoice(cfg ChoiceConfig, d ChoiceDeps) (*Choice, error) {
	if capability.IsNil(d.Base) || d.Base.ID() == "" || capability.IsNil(d.Members) || d.Members.Identity() == "" || capability.IsNil(d.Verifier) {
		return nil, errors.New("missing BatchBFT choice dependency")
	}
	cfg = cfg.Defaults()
	if err := cfg.ValidateBatch(); err != nil {
		return nil, err
	}
	return &Choice{d.Base, d, cfg}, nil
}

func (c *Choice) ID() string {
	return fmt.Sprintf("%s/%x/%x", (schedule{ChoiceConfig: c.cfg}).version(0), c.deps.Members.Identity(), c.BaseChoice.ID())
}

func (c *Choice) AllowsSideBranchPruning() bool {
	p, ok := c.BaseChoice.(chain.SideBranchPruning)
	return ok && p.AllowsSideBranchPruning()
}
func (c *Choice) CheckReference(ctx context.Context, r chain.BranchReference) error {
	if capability.IsNil(c.deps.References) {
		return chain.ErrDependency
	}
	return c.deps.References.CheckReference(ctx, r)
}

func (v *verifier) VerifyDecisionAt(ctx context.Context, l core.LedgerReader, anchor core.Block, d chain.Decision) error {
	if capability.IsNil(l) {
		return errors.New("missing BatchBFT decision ledger")
	}
	return v.VerifyDecision(composed.WithHistory(ctx, l), anchor, d)
}

func (v *verifier) VerifyDecision(ctx context.Context, anchor core.Block, d chain.Decision) error {
	c, err := v.CommitteeAt(ctx, anchor)
	if err != nil {
		return err
	}
	_, err = c.decisionProof(ctx, d)
	return err
}

func (c *Committee) decisionProof(ctx context.Context, d chain.Decision) (Proof, error) {
	if !c.point.matchesDecision(d, d.To.ID) {
		return nil, errors.New("unexpected BatchBFT decision boundary")
	}
	var proof Proof
	if err := wirecodec.Unmarshal(d.Proof, &proof); err != nil {
		return nil, err
	}
	if err := c.VerifyProof(ctx, proof); err != nil {
		return nil, err
	}
	if proof[0].Phase != Precommit || proof[0].Value != d.To.ID {
		return nil, errors.New("wrong BatchBFT decision proof")
	}
	return proof, nil
}

func (v *verifier) SlotEnd(h uint64) (int64, error) {
	if h == math.MaxUint64 {
		return 0, errors.New("BatchBFT slot overflow")
	}
	return v.rule.Timestamp(h + 1)
}

func (c *Choice) NewConfirmationReader(store core.ChainStore) (shard.ConfirmationReader, error) {
	l, ok := store.(interface {
		authorityLedger
		Finality(context.Context) (chain.Decision, bool, error)
	})
	if !ok {
		return nil, errors.New("BatchBFT requires installed finality and ancestry")
	}
	return func(ctx context.Context, _ core.ID) (uint64, core.ID, error) {
		d, pending, err := l.Finality(ctx)
		if err != nil {
			return 0, "", err
		}
		if pending {
			return 0, "", chain.ErrDependency
		}
		if d.To.ID == "" || d.To.Height > 0 && len(d.Proof) == 0 {
			return 0, "", core.ErrConflict
		}
		return d.To.Height, d.To.ID, nil
	}, nil
}

func (c *Choice) FinalizedRoster(ctx context.Context, id, height uint64) (core.ID, []byte, error) {
	reader, ok := c.deps.References.(shard.FinalizedRosterReader)
	if !ok {
		return "", nil, errors.New("BatchBFT requires installed roster reader")
	}
	return reader.FinalizedRoster(ctx, id, height)
}

// RetainValidationStates keeps historical parent authorization reproducible
// on full nodes where the hub serves dynamic roster requests.
func (v *verifier) RetainValidationStates() bool {
	_, ok := v.deps.References.(shard.FinalizedRosterReader)
	return ok
}

func (c *Choice) SupportsDynamicReferences() bool {
	r, ok := c.deps.References.(shard.FinalizedRosterReader)
	return ok && !capability.IsNil(r)
}
