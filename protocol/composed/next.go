package composed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// childParent strips auxiliary certificates, which can vary for the same ID.
// Replay uses only this step and keeps the received child's header.
func (p *Protocol) childParent(parent core.Block) (Envelope, error) {
	old, err := Unwrap(parent)
	if err != nil {
		return Envelope{}, err
	}
	if old.Header.Height == math.MaxUint64 || !bytes.Equal(old.Header.Binding, p.binding) {
		return Envelope{}, fmt.Errorf("invalid parent")
	}
	old.Proof = nil
	return old, nil
}

// nextBlock leaves position and producer unset for deterministic empty slots.
func (p *Protocol) nextBlock(parent core.Block) (Envelope, Envelope, error) {
	old, err := p.childParent(parent)
	if err != nil {
		return Envelope{}, Envelope{}, err
	}
	h := Header{Type: p.genesis.Header.Type, Version: p.genesis.Header.Version, Binding: bytes.Clone(p.binding), Parent: []byte(parent.ID()), Height: old.Header.Height + 1}
	return old, Envelope{Header: h}, nil
}

// localPosition seeds proposals and admission. A ViewRule can replace this
// timestamp during drafting, while admission never invokes consensus rules.
func (p *Protocol) localPosition(parent Header, h *Header) {
	h.Timestamp = p.cfg.Clock().Unix()
	if h.Timestamp <= parent.Timestamp {
		h.Timestamp = parent.Timestamp + 1
	}
	h.Producer = bytes.Clone(p.cfg.Producer)
}

func (p *Protocol) draftBody(ctx context.Context, parent *Header, b *Envelope) error {
	b.Header.TransactionsRoot = p.bodyRoot(*b)
	links, err := p.draftLinks(ctx, parent, b.Header.Height)
	if errors.Is(err, shardcap.ErrUnavailable) && replication.OnlyExpected(err, func(e error) bool { return e == chain.ErrDependency }) {
		// Missing neighbor data delays the proposal, never implies an empty list.
		return fmt.Errorf("%w: %v", core.ErrNoProposal, err)
	}
	b.Header.NeighborRefs = links
	return err
}
