package poa

// S5.9 experiment (docs/sharding/s5-direct-neighbors.md; not the default
// protocol): a non-root shard's normal blocks declare the shard's own final
// prefix, so a direct child can confirm its parent anchor from the parent's
// signed headers alone — no grandparent headers, no nested proofs, no relay.
//
// The declaration rides in Header.Finality (Finality.Claim), which the block
// signature already covers: no extra signature. A producer claims exactly the
// finality floor its ledger had persisted before it signs; the claim names a
// strict ancestor of the block and may repeat an older claim, so signing
// never waits for new finality. Placeholders carry no claim.

import (
	"context"
	"encoding/json"
	"fmt"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// ClaimLedger is the local ledger a ClaimChoice reads: the persisted finality
// floor (what the producer declares) and ancestry (what validation checks).
type ClaimLedger interface {
	core.ChainStore
	chaincap.AncestorIndex
	FinalityFloor(ctx context.Context) (core.ID, error)
}

// ClaimChoice is Choice plus signed finality declarations.
type ClaimChoice struct {
	*Choice
	ledger ClaimLedger
	// Claimed counts blocks drafted with a claim above genesis (metrics).
	Claimed int
}

func NewClaimChoice(c ChoiceConfig, d ChoiceDeps) (*ClaimChoice, error) {
	base, e := NewChoice(c, d)
	if e != nil {
		return nil, e
	}
	base.id = "claims/" + base.id
	return &ClaimChoice{Choice: base}, nil
}

// Bind attaches the node's ledger (built after the protocol). Without it the
// choice drafts no claims and checks only the claim's shape.
func (c *ClaimChoice) Bind(l ClaimLedger) { c.ledger = l }

// Claim returns the finality declaration of a header (nil when none).
func Claim(e composed.Envelope) (*Checkpoint, error) {
	f, e2 := HeaderFinality(e)
	if e2 != nil {
		return nil, e2
	}
	return f.Claim, nil
}

func withClaim(raw []byte, claim *Checkpoint) ([]byte, error) {
	var f Finality
	if e := json.Unmarshal(raw, &f); e != nil {
		return nil, e
	}
	f.Claim = claim
	return json.Marshal(f)
}

// Certificate adds the persisted floor to the base field. A floor off the
// parent's chain (never expected: storage keeps the head above it) is not
// claimed.
func (c *ClaimChoice) Certificate(ctx context.Context, parent composed.Envelope) ([]byte, error) {
	raw, e := c.Choice.Certificate(ctx, parent)
	if e != nil || c.ledger == nil {
		return raw, e
	}
	claim, e := c.floor(ctx, parent)
	if e != nil || claim == nil {
		return raw, e
	}
	c.Claimed++
	return withClaim(raw, claim)
}

func (c *ClaimChoice) floor(ctx context.Context, parent composed.Envelope) (*Checkpoint, error) {
	id, e := c.ledger.FinalityFloor(ctx)
	if e != nil || id == "" {
		return nil, e
	}
	b, e := c.ledger.Block(ctx, id)
	if e != nil {
		return nil, e
	}
	v, e := composed.Unwrap(b)
	if e != nil {
		return nil, e
	}
	h := v.Header.Height
	if h == 0 || h > parent.Header.Height {
		return nil, nil
	}
	if at, e := c.ledger.AncestorAt(ctx, parent.ID(), h); e != nil || at != id {
		return nil, nil
	}
	return &Checkpoint{Height: h, ID: []byte(id)}, nil
}

// PlaceholderFinality never carries a claim: placeholders hold no locally
// observed state.
func (c *ClaimChoice) PlaceholderFinality(ctx context.Context, parent composed.Envelope) ([]byte, error) {
	return c.Choice.PlaceholderFinality(ctx, parent)
}

// ValidateFinality checks the claim — a strict ancestor of b on b's own
// chain, absent from placeholders — then the base field without it.
func (c *ClaimChoice) ValidateFinality(ctx context.Context, parent, b composed.Envelope) error {
	f, e := HeaderFinality(b)
	if e != nil {
		return e
	}
	if f.Claim != nil {
		if e := c.checkClaim(ctx, parent, b, *f.Claim); e != nil {
			return e
		}
		raw, e := withClaim(b.Header.Finality, nil)
		if e != nil {
			return e
		}
		b.Header.Finality = raw
	}
	return c.Choice.ValidateFinality(ctx, parent, b)
}

func (c *ClaimChoice) checkClaim(ctx context.Context, parent, b composed.Envelope, cl Checkpoint) error {
	if composed.IsPlaceholder(b) {
		return fmt.Errorf("placeholder carries a finality claim")
	}
	if len(cl.ID) != 32 || cl.Height == 0 || cl.Height >= b.Header.Height {
		return fmt.Errorf("finality claim must name a strict ancestor")
	}
	if cl.Height == parent.Header.Height {
		if core.ID(string(cl.ID)) != parent.ID() {
			return fmt.Errorf("finality claim off the block's chain")
		}
		return nil
	}
	if c.ledger == nil {
		return nil
	}
	at, e := c.ledger.AncestorAt(ctx, parent.ID(), cl.Height)
	if e != nil {
		return fmt.Errorf("finality claim ancestry: %w", e)
	}
	if at != core.ID(string(cl.ID)) {
		return fmt.Errorf("finality claim off the block's chain")
	}
	return nil
}

var (
	_ composed.FinalityChoice    = (*ClaimChoice)(nil)
	_ composed.PlaceholderChoice = (*ClaimChoice)(nil)
)
