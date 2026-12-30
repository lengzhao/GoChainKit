package account

import (
	"encoding/hex"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
)

// Platform is what a wallet needs to sign for and route to every shard.
type Platform struct {
	// Root transfers are implicit. Only opted-in child shards are listed.
	SPCTransferShards []uint64        `json:"spcTransferShards,omitempty"`
	Platform          string          `json:"platform"`
	ShardCount        uint64          `json:"shardCount"`
	Shards            []PlatformShard `json:"shards"`
}

// PublicationProfile describes the source protocol of one executing shard.
type PublicationProfile struct {
	Compiler       [32]byte `json:"compiler"`
	Runtime        [32]byte `json:"runtime"`
	Window         uint64   `json:"window"`
	BaseGas        uint64   `json:"baseGas"`
	ByteGas        uint64   `json:"byteGas"`
	StoreByteGas   uint64   `json:"storeByteGas"`
	CompileGas     uint64   `json:"compileGas"`
	MaxSourceBytes uint64   `json:"maxSourceBytes"`
}

type PlatformShard struct {
	MaxGasPrice assetcap.Amount     `json:"maxGasPrice,omitzero"`
	Publication *PublicationProfile `json:"publication,omitempty"`
	ID          uint64              `json:"id"`
	Network     string              `json:"network"`
	Chain       string              `json:"chain"` // hex ShardChainID, the signing domain
	Fees        assetcap.FeeRule    `json:"fees"`
}

func (p *Platform) Validate() error { return p.ValidateForSigning(0) }

// ValidateForSigning checks the complete topology but requires the chain
// binding only for the payer. Zero requires all bindings for offline export.
func (p *Platform) ValidateForSigning(payer uint64) error {
	if p.ShardCount == 0 || int(p.ShardCount) != len(p.Shards) {
		return fmt.Errorf("platform: shardCount %d with %d shards", p.ShardCount, len(p.Shards))
	}
	for i, s := range p.Shards {
		if s.ID == 0 || i > 0 && s.ID <= p.Shards[i-1].ID || s.Network == "" {
			return fmt.Errorf("platform: shard %d incomplete or out of order", s.ID)
		}
		if payer != 0 && payer != s.ID {
			continue
		}
		if c, e := hex.DecodeString(s.Chain); e != nil || len(c) == 0 {
			return fmt.Errorf("platform: shard %d chain unknown (unreachable when saved?)", s.ID)
		}
	}
	if payer != 0 {
		if _, ok := p.Shard(payer); !ok {
			return fmt.Errorf("unknown paying shard %d", payer)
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

// ShardStatus is one row of GET /v1/shards.
type ShardStatus struct {
	DynamicFee   bool                `json:"dynamicFee,omitempty"`
	Publication  *PublicationProfile `json:"publication,omitempty"`
	SPCTransfers bool                `json:"spcTransfers,omitempty"`
	ID           uint64              `json:"id"`
	Network      string              `json:"network"`
	Endpoints    []string            `json:"endpoints"`
	Reachable    bool                `json:"reachable"`
	Node         string              `json:"node,omitempty"`
	Chain        string              `json:"chain,omitempty"`
	Head         any                 `json:"head,omitempty"`
	Error        string              `json:"error,omitempty"`
}
