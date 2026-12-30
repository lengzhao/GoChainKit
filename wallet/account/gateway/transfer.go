package gateway

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/client/gateway"
	gck "github.com/lengzhao/GoChainKit/wallet/account"
)

type TransferStatus = gateway.TransferStatus
type Tracking = gateway.Tracking

var ErrNoTransferQuery = gateway.ErrNoTransferQuery

func transferID(origin uint64, id string) (string, error) {
	if origin == 0 || len(id) != 64 {
		return "", errors.New("gochainkit: expected a source shard and 32-byte transaction ID")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", err
	}
	return strings.ToLower(id), nil
}

// Transfer reads one gateway view. Use Stage() to interpret hop evidence.
func (g *Gateway) Transfer(ctx context.Context, origin uint64, id string) (TransferStatus, error) {
	id, err := transferID(origin, id)
	if err != nil {
		return TransferStatus{}, err
	}
	return g.client().Transfer(ctx, origin, id)
}

// Track follows the canonical route. Check Reached even when err is nil:
// the observation window may end with partial history.
func (g *Gateway) Track(ctx context.Context, origin uint64, id, until string, window time.Duration) (*Tracking, error) {
	id, err := transferID(origin, id)
	if err != nil {
		return nil, err
	}
	if window <= 0 {
		return nil, errors.New("gochainkit: tracking window must be positive")
	}
	return g.client().Track(ctx, origin, id, until, window)
}

// TransferOf binds a gateway view to the signed bytes and execution chain.
// Derive the amount and destination from the transaction, ignoring UI summaries.
func (g *Gateway) TransferOf(ctx context.Context, p *gck.Platform, s gck.Signed) (TransferStatus, error) {
	t, err := s.Resolve(p)
	if err != nil {
		return TransferStatus{}, err
	}
	if t.Kind != gck.KindXTransfer || t.DstShard == nil {
		return TransferStatus{}, errors.New("gochainkit: expected a cross-shard transfer")
	}
	v, err := g.Transfer(ctx, s.Shard, s.ID)
	if err != nil {
		return TransferStatus{}, err
	}
	if (v.Status == gateway.TransferUnknown || v.Status == gateway.TransferIncomplete) && v.Dst == 0 && v.Amount.IsZero() {
		return v, nil
	}
	if v.Dst != *t.DstShard || v.Amount != asset.Units(t.Amount) {
		return TransferStatus{}, errors.New("gochainkit: destination or amount differs from signed transfer")
	}
	return v, nil
}

// Finality reports the canonical block and the node's installed decision.
func (g *Gateway) Finality(ctx context.Context, shard, height uint64) (gateway.Finality, error) {
	return g.client().Finality(ctx, shard, height)
}
