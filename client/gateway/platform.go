package gateway

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
)

// Platform is what a wallet needs to sign for and route to every shard.
type Platform struct {
	Platform   string          `json:"platform"`
	ShardCount uint64          `json:"shardCount"`
	Shards     []PlatformShard `json:"shards"`
}

type PlatformShard struct {
	ID      uint64    `json:"id"`
	Network string    `json:"network"`
	Chain   string    `json:"chain"` // hex ShardChainID, the signing domain
	Fees    ChainFees `json:"fees"`
}

// ChainFees is one chain's fee table entry (protocol.md 各链独立定价): the
// minimum Fee of a local and a cross-shard transfer and the contract gas
// price, in force from local height From. Only the executing chain charges.
type ChainFees = account.FeeRule

// Quote is the minimum Fee of t on chain shard: the chain's transfer or
// cross-shard minimum, or GasLimit × gas price for contracts.
func (p *Platform) Quote(shard uint64, t account.Transaction) (assetcap.Amount, error) {
	ps, ok := p.Shard(shard)
	if !ok {
		return assetcap.Amount{}, fmt.Errorf("shard %d not in platform (shards %v)", shard, p.IDs())
	}
	f := ps.Fees
	if call, ok := t.Native(); ok {
		return call.MinimumFee(f), nil
	}
	switch t.Kind {
	case account.KindTransfer:
		return f.Transfer, nil
	case account.KindDeploy, account.KindCall:
		price := f.GasPrice
		if price.IsZero() {
			price = account.DefaultGasSchedule.GasPrice
		}
		q, err := price.MulUint64(t.Gas())
		if err != nil {
			return assetcap.Amount{}, errors.New("gas × gas price overflows")
		}
		return q, nil
	}
	return assetcap.Amount{}, fmt.Errorf("no quote for kind %d", t.Kind)
}

func (p *Platform) Validate() error {
	if p.ShardCount == 0 || int(p.ShardCount) != len(p.Shards) {
		return fmt.Errorf("platform: shardCount %d with %d shards", p.ShardCount, len(p.Shards))
	}
	for i, s := range p.Shards {
		if s.ID == 0 || i > 0 && s.ID <= p.Shards[i-1].ID || s.Network == "" {
			return fmt.Errorf("platform: shard %d incomplete or out of order", s.ID)
		}
		if c, e := hex.DecodeString(s.Chain); e != nil || len(c) == 0 {
			return fmt.Errorf("platform: shard %d chain unknown (unreachable when saved?)", s.ID)
		}
	}
	return nil
}

// Shard returns shard id; IDs are sparse once the root creates shards.
func (p *Platform) Shard(id uint64) (*PlatformShard, bool) {
	for i := range p.Shards {
		if p.Shards[i].ID == id {
			return &p.Shards[i], true
		}
	}
	return nil, false
}

func (p *Platform) IDs() []uint64 {
	out := make([]uint64, len(p.Shards))
	for i, s := range p.Shards {
		out[i] = s.ID
	}
	return out
}

func (p *Platform) ChainID(s uint64) core.ID {
	ps, ok := p.Shard(s)
	if !ok {
		return ""
	}
	c, err := hex.DecodeString(ps.Chain)
	if err != nil {
		return ""
	}
	return core.ID(c)
}

// Signed is a signed transaction ready for submission.
type Signed struct {
	MessageID string          `json:"messageID,omitempty"`
	ID        string          `json:"id"`
	Shard     uint64          `json:"shard"`
	DstShard  *uint64         `json:"dstShard,omitempty"`
	Kind      string          `json:"kind"`
	Operation string          `json:"operation"`
	Fee       assetcap.Amount `json:"fee"`             // charged on Shard only (cap for contracts)
	Amount    assetcap.Amount `json:"amount,omitzero"` // credited in full on DstShard for xtransfer
	Nonce     uint64          `json:"nonce"`
	Contract  string          `json:"contract,omitempty"` // deploy: the contract's 32-byte address
	Data      string          `json:"data"`               // base64 canonical transaction
}

// Transaction decodes the signed transaction.
func (s Signed) Transaction() (account.Transaction, error) {
	data, e := base64.StdEncoding.DecodeString(s.Data)
	if e != nil {
		return account.Transaction{}, fmt.Errorf("signed transaction data: %w", e)
	}
	var t account.Transaction
	if e = wirecodec.Unmarshal(data, &t); e != nil {
		return account.Transaction{}, fmt.Errorf("signed transaction data: %w", e)
	}
	if s.Shard == 0 || t.Shard == nil || *t.Shard != s.Shard {
		return account.Transaction{}, errors.New("signed transaction: shard does not match its data")
	}
	return t, nil
}
