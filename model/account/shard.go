package account

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"strconv"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

const MaxTransactionBytes = 4096

type ShardConfig = system.ShardConfig

// ShardNetwork is the composed network name of shard id (protocol.md D2).
func ShardNetwork(platform []byte, id uint64) string {
	return "gck-shard/" + hex.EncodeToString(platform) + "/" + strconv.FormatUint(id, 10)
}

func (e *Engine) PlatformID() []byte {
	if e.shard == nil {
		return nil
	}
	return bytes.Clone(e.shard.Platform)
}

// checkShardConfig binds the shard settings to the network name, which the
// composed genesis binding already commits to.
func checkShardConfig(c Config) error {
	if c.Shard == nil {

		return nil
	}
	s := c.Shard
	if len(s.Platform) != shardcap.HashSize || s.ID == 0 {
		return fmt.Errorf("invalid shard configuration")
	}
	if s.Management != nil {
		if s.ID != system.RootShard {
			return fmt.Errorf("only the root shard hosts the management contract")
		}
		if err := s.Management.Validate(); err != nil {
			return err
		}
	}
	if c.Network != ShardNetwork(s.Platform, s.ID) {
		return fmt.Errorf("shard network must be %s", ShardNetwork(s.Platform, s.ID))
	}
	if s.Election != nil {
		if s.Governance != nil {
			return fmt.Errorf("term elections cannot use parent-directed member changes")
		}
		if err := s.Election.Validate(); err != nil {
			return err
		}
	}
	if s.Governance != nil {
		return s.Governance.Validate()
	}
	return nil
}

// checkKind applies the stateless chain-selection rules of protocol.md D4–D8
// so pools, builders and importers reject misdirected transactions alike.
// The signed Shard selects the executing chain; no address implies a shard.
// A transaction another shard would accept fails with WrongShardError.
func (e *Engine) checkKind(p *transaction) error {
	t := p.value
	if e.shard == nil {
		if t.nativeAddress() {
			return fmt.Errorf("cross-shard transaction on an unsharded chain")
		}
		if t.Shard != nil && *t.Shard != 0 {
			return fmt.Errorf("transaction for shard %d on an unsharded chain", *t.Shard)
		}
		return nil
	}
	if t.Shard == nil {
		return fmt.Errorf("transaction shard required on a sharded platform")
	}
	shard := *t.Shard
	// Which shards exist is dynamic: routing checks the destination against
	// the block's activation table (Layout.Route).
	self := e.shard.ID
	if shard == 0 {
		return fmt.Errorf("shard 0 is reserved for single chains")
	}
	if p.native != nil {
		if err := e.native.Check(*p.native); err != nil {
			return err
		}
	}
	if shard != self {
		return &WrongShardError{Shard: self, Expected: shard}
	}
	return nil
}

const supplyKey = "shard/supply"

type Supply = system.Supply

func ReadSupply(ctx context.Context, s core.StateReader) (Supply, error) {
	return system.ReadSupply(ctx, s)
}

// block returns the shard input of the block env executes, nil off sharded
// chains and for contexts without one (queries, pools of plain chains).
func (e *Engine) block(env model.ExecutionContext) (*shardcap.Block, error) {
	c, ok := env.(shardcap.BlockContext)
	if !ok || env == nil {
		return nil, nil
	}
	b := c.ShardBlock()
	if b == nil {
		return nil, nil
	}
	if e.shard == nil {
		// Without shard configuration the engine sends nothing, so only a
		// credit could reach it.
		if len(b.Inputs) != 0 {
			return nil, fmt.Errorf("unsharded account engine cannot credit inbound messages")
		}
		return nil, nil
	}
	if b.Layout == nil || b.Layout.Shard != e.shard.ID || !bytes.Equal(b.Layout.Platform[:], e.shard.Platform) {
		return nil, fmt.Errorf("block shard input belongs to another chain")
	}
	return b, nil
}

func addAmount(a, b assetcap.Amount) (assetcap.Amount, error) { return a.Add(b) }

// admitRules applies the height- and layout-dependent rules a pool can check
// against the next block: the fee in force and, for a cross-shard transfer,
// its route.
func (e *Engine) admitRules(t *transaction, next model.ExecutionContext) error {
	rule, err := e.feesAt(next)
	if err != nil {
		return err
	}
	if err := e.checkFee(t.value, t.native, rule); err != nil {
		return err
	}
	_, err = e.block(next)
	return err
}

// OutboundEnvelopes implements cap/shard.Outbound: the envelopes one block's
// receipts send, in execution order.
func (e *Engine) OutboundEnvelopes(receipts []core.Receipt) ([]shardcap.Envelope, error) {
	var out []shardcap.Envelope
	for _, r := range receipts {
		ms, err := ReceiptMessages(r.Data, [32]byte(e.shard.Platform))
		if err != nil {
			return nil, err
		}
		out = append(out, ms...)
	}
	return out, nil
}

var _ shardcap.Outbound = (*Engine)(nil)
