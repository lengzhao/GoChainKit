package batchbft

import (
	"bytes"
	"context"
	"errors"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

func (v *verifier) VerifySegment(ctx context.Context, l core.LedgerReader, d chain.Decision) error {
	anchor, err := l.Block(ctx, d.From.ID)
	if err != nil {
		return err
	}
	c, err := v.CommitteeAt(composed.WithHistory(ctx, l), anchor)
	if err != nil {
		return err
	}
	if _, err = c.decisionProof(ctx, d); err != nil {
		return err
	}
	h := historyReader{v.p, l}
	body, err := h.collect(ctx, c.point, d.To.ID)
	if err != nil {
		return err
	}
	id, _, err := h.VerifyHistory(ctx, c.point, body)
	if err == nil && id != d.To.ID {
		return core.ErrConflict
	}
	return err
}

// Journal bodies contain full block bytes in ascending order. An ID supplied
// by a peer is never a substitute for locally executed, available blocks.
type historyReader struct {
	protocol composed.DecisionProtocol
	ledger   core.LedgerReader
}

func (h historyReader) collect(ctx context.Context, p Checkpoint, id core.ID) ([]byte, error) {
	blocks := make([][]byte, p.H-p.F)
	for i := len(blocks) - 1; i >= 0; i-- {
		b, err := h.ledger.Block(ctx, id)
		if err != nil {
			return nil, err
		}
		if blocks[i], err = h.protocol.EncodeBlock(b); err != nil {
			return nil, err
		}
		if id, err = h.protocol.Parent(b); err != nil {
			return nil, err
		}
	}
	if id != p.Anchor {
		return nil, core.ErrConflict
	}
	return wirecodec.Marshal(blocks)
}

func (h historyReader) VerifyHistory(ctx context.Context, p Checkpoint, body []byte) (core.ID, uint64, error) {
	var blocks [][]byte
	if err := wirecodec.Unmarshal(body, &blocks); err != nil {
		return "", 0, err
	}
	if uint64(len(blocks)) != p.H-p.F {
		return "", 0, errors.New("incomplete BatchBFT history")
	}
	parent, err := h.ledger.Block(ctx, p.Anchor)
	if err != nil {
		return "", 0, err
	}
	var score uint64
	for i, raw := range blocks {
		b, err := h.protocol.DecodeBlock(raw)
		if err != nil {
			return "", 0, err
		}
		stored, err := h.ledger.Block(ctx, b.ID())
		if err != nil {
			return "", 0, err
		}
		data, err := h.protocol.EncodeBlock(stored)
		if err != nil {
			return "", 0, err
		}
		if !bytes.Equal(raw, data) {
			return "", 0, errors.New("BatchBFT history differs from stored block")
		}
		snap, err := h.ledger.Snapshot(ctx, parent.ID())
		if err != nil {
			return "", 0, err
		}
		result, err := h.protocol.ExecuteWithHistory(ctx, h.ledger, snap, b)
		if err = errors.Join(err, snap.Close()); err != nil {
			return "", 0, err
		}
		if err = h.protocol.ValidateBlock(ctx, h.ledger, parent, b, result); err != nil {
			return "", 0, err
		}
		e, err := composed.Unwrap(b)
		if err != nil || e.Header.Height != p.F+uint64(i)+1 || core.ID(e.Header.Binding) != p.Chain || len(e.Header.Timeout) != 0 {
			return "", 0, errors.New("invalid BatchBFT block position")
		}
		if !composed.IsPlaceholder(e) {
			if len(e.Proof) == 0 {
				return "", 0, errors.New("unsigned BatchBFT producer")
			}
			score++
		}
		parent = b
	}
	return parent.ID(), score, nil
}

// ValidationRoster resolves the authority for a verified block, not its successor.
