// Package accountwallet builds and signs account transactions offline.
package accountwallet

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	"github.com/lengzhao/GoChainKit/contract/codec"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
)

// Wallet signs using a caller-supplied signing capability.
type Wallet struct {
	signer signcap.Signer
	Key    ed25519.PublicKey
	Addr   assetcap.Address
}

func New(ctx context.Context, s signcap.Signer) (*Wallet, error) {
	if s == nil {
		return nil, fmt.Errorf("account signer required")
	}
	pub, e := s.PublicKey(ctx)
	if e != nil {
		return nil, e
	}
	if pub.Algorithm != account.KeyAlgorithm || len(pub.Bytes) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("signer does not provide an account key")
	}
	return &Wallet{signer: s, Key: ed25519.PublicKey(pub.Bytes), Addr: asset.AddressOf(pub.Bytes)}, nil
}

// QuoteAndSign applies the executing shard's minimum unless override
// specifies a higher fee. Candidate registration requires the member's
// proof before the account signs the resulting payload.
func (w *Wallet) QuoteAndSign(ctx context.Context, p *query.Platform, shard uint64, t account.Transaction, override *assetcap.Amount, member signcap.Signer) (query.Signed, error) {
	quote, err := Quote(p, shard, t)
	if err != nil {
		return query.Signed{}, err
	}
	t.Fee = quote
	if override != nil {
		if override.Less(quote) {
			return query.Signed{}, fmt.Errorf("--fee %s below chain %d's minimum %s for this transaction", *override, shard, quote)
		}
		t.Fee = *override
	}
	if member != nil {
		t.Shard, t.PublicKey = account.ShardID(shard), w.Key
		call, ok := t.Native()
		if !ok || call.Method != "RegisterCandidate" {
			return query.Signed{}, fmt.Errorf("invalid candidate call")
		}
		if err := call.SignCandidate(ctx, member, p.ChainID(shard)); err != nil {
			return query.Signed{}, err
		}
		payload, err := call.Encode()
		if err != nil {
			return query.Signed{}, err
		}
		t.Payload = &payload
	}
	return w.Sign(ctx, p, shard, t)
}

// Sign sets the executing chain and signs t under that chain's ID; the
// signature covers Shard and DstShard.
func (w *Wallet) Sign(ctx context.Context, p *query.Platform, shard uint64, t account.Transaction) (query.Signed, error) {
	if _, ok := p.Shard(shard); !ok {
		return query.Signed{}, fmt.Errorf("shard %d not in platform", shard)
	}
	call, native := t.Native()
	var dst *uint64
	if native {
		dst = call.Destination()
	}
	if dst != nil {
		if _, ok := p.Shard(*dst); !ok {
			return query.Signed{}, fmt.Errorf("destination shard %d not in platform", *dst)
		}
	}
	if native && call.Method == "Transfer" && (dst == nil || !shardcap.Adjacent(shard, *dst)) {
		return query.Signed{}, fmt.Errorf("cross-shard transfer requires a destination adjacent to shard %d", shard)
	}
	t.Shard = account.ShardID(shard)
	chain := p.ChainID(shard)
	if chain == "" {
		return query.Signed{}, fmt.Errorf("missing signing chain for shard %d", shard)
	}
	if e := t.Sign(ctx, w.signer, chain); e != nil {
		return query.Signed{}, e
	}
	tx, e := account.Wrap(t, chain)
	if e != nil {
		return query.Signed{}, e
	}
	data, e := wirecodec.Marshal(t)
	if e != nil {
		return query.Signed{}, e
	}
	if native && (call.Method == "Delegate" || call.Method == "RegisterCandidate") && dst != nil && !shardcap.Adjacent(shard, *dst) {
		return query.Signed{}, fmt.Errorf("cross-shard election call requires a destination adjacent to shard %d", shard)
	}
	kind := map[uint8]string{account.KindTransfer: "transfer", account.KindDeploy: "deploy", account.KindCall: "call"}[t.Kind]
	operation := kind
	var amount assetcap.Amount
	if p, ok := t.Payload.(*account.TransferPayload); ok {
		amount = p.Amount
	}
	if native {
		operation = strings.ToLower(call.Method[:1]) + call.Method[1:]
		if call.Method == "Transfer" {
			operation = "xtransfer"
		}
		if call.Method == "RegisterCandidate" {
			operation = "candidate"
		}
		amount = call.Amount()
	}
	var messageID string
	if dst != nil {
		if platform, err := hex.DecodeString(p.Platform); err == nil && len(platform) == 32 {
			id := shardcap.MessageID([32]byte(platform), shard, [32]byte([]byte(tx.ID())), 0)
			messageID = hex.EncodeToString(id[:])
		}
	}
	return query.Signed{MessageID: messageID, ID: hex.EncodeToString([]byte(tx.ID())), Shard: shard, DstShard: dst, Kind: kind, Operation: operation, Nonce: t.Nonce, Fee: t.Fee, Amount: amount, Data: base64.StdEncoding.EncodeToString(data)}, nil
}

// Transfer builds a transfer on the executing chain, or a cross-shard one
// credited on chain dst when dst is set; to may be the sender itself.
func (w *Wallet) Transfer(to assetcap.Address, amount, fee assetcap.Amount, nonce uint64, dst *uint64) account.Transaction {
	if dst == nil {
		return account.Transaction{Kind: account.KindTransfer, Nonce: nonce, Fee: fee, Payload: &account.TransferPayload{To: to, Amount: amount}}
	}
	return account.Transaction{Kind: account.KindCall, Nonce: nonce, Fee: fee, Payload: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: *dst, To: to, Amount: amount})}
}

// Deploy builds a deployment of pkg on chain shard and returns its code
// address: it depends on the package alone, so the same package has the same
// address on every chain, each chain with its own state, and deploys once
// per chain.
func (w *Wallet) Deploy(p *query.Platform, shard uint64, pkg []byte, gas uint64, fee assetcap.Amount, nonce uint64) (account.Transaction, assetcap.Address, error) {
	if _, ok := p.Shard(shard); !ok {
		return account.Transaction{}, assetcap.Address{}, fmt.Errorf("shard %d not in platform", shard)
	}
	code, e := account.CompressCode(pkg)
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	id, e := artifact.Address(pkg)
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	addr, e := account.ContractAddress(id)
	if e != nil {
		return account.Transaction{}, assetcap.Address{}, e
	}
	return account.Transaction{Kind: account.KindDeploy, Nonce: nonce, Fee: fee, Payload: &account.DeployPayload{Code: code, GasLimit: gas}}, addr, nil
}

// Call builds a call of function on contract with typed args.
func (w *Wallet) Call(c assetcap.Address, function string, args []any, gas uint64, fee assetcap.Amount, nonce uint64) (account.Transaction, error) {
	in, e := codec.EncodeCall(function, args...)
	if e != nil {
		return account.Transaction{}, e
	}
	return account.Transaction{Kind: account.KindCall, Nonce: nonce, Fee: fee, Payload: &account.CallPayload{Contract: c, Input: in, GasLimit: gas}}, nil
}
