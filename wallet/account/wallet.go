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
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/common/asset"
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	"github.com/lengzhao/GoChainKit/core"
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

// CandidateSigner pairs the registration key with its proof verifier.
type CandidateSigner struct {
	Signer   signcap.Signer
	Verifier signcap.Verifier
}

// QuoteAndSign applies the executing shard's minimum unless override
// specifies a higher fee. Candidate registration requires the member's
// proof before the account signs the resulting payload.
func (w *Wallet) QuoteAndSign(ctx context.Context, p *query.Platform, shard uint64, t account.Transaction, override *assetcap.Amount, member *CandidateSigner) (query.Signed, error) {
	if p == nil || shard == 0 || t.Nonce == 0 || len(t.Signature) != 0 || t.Shard != nil && *t.Shard != shard {
		return query.Signed{}, fmt.Errorf("unsigned transaction, matching shard and nonce required")
	}
	chain := p.ChainID(shard)
	if chain == "" {
		return query.Signed{}, fmt.Errorf("missing signing chain for shard %d", shard)
	}
	t.Shard = account.ShardID(shard)
	if dst := t.Destination(); dst != nil {
		if _, ok := p.Shard(*dst); !ok || !shardcap.Adjacent(shard, *dst) {
			return query.Signed{}, fmt.Errorf("destination shard %d must exist and be adjacent to shard %d", *dst, shard)
		}
	}
	quote, err := Quote(p, shard, t)
	if err != nil {
		return query.Signed{}, err
	}
	t.MaxFee = quote
	if override != nil {
		ps, _ := p.Shard(shard)
		minimum, err := account.MinimumFee(t, ps.Fees, account.DefaultGasSchedule.GasPrice)
		if err != nil {
			return query.Signed{}, err
		}
		if override.Less(minimum) {
			return query.Signed{}, fmt.Errorf("--fee %s below chain %d's minimum %s for this transaction", *override, shard, minimum)
		}
		t.MaxFee = *override
	}
	if member != nil {
		t.PublicKey = w.Key
		call, ok := t.Native()
		if !ok || call.Method != "Register" {
			return query.Signed{}, fmt.Errorf("invalid candidate call")
		}
		if err := call.SignCandidate(ctx, member.Signer, chain, member.Verifier); err != nil {
			return query.Signed{}, err
		}
		payload, err := call.Encode()
		if err != nil {
			return query.Signed{}, err
		}
		t.Call = payload
	}
	if err := t.Sign(ctx, w.signer, chain); err != nil {
		return query.Signed{}, err
	}
	out, err := EncodeSigned(t, chain)
	if err != nil {
		return query.Signed{}, err
	}
	if out.DstShard != nil {
		if platform, err := hex.DecodeString(p.Platform); err == nil && len(platform) == 32 {
			txID, _ := hex.DecodeString(out.ID)
			id := shardcap.MessageID([32]byte(platform), shard, [32]byte(txID), 0)
			out.MessageID = hex.EncodeToString(id[:])
		}
	}
	return out, nil
}

// Sign checks the supplied fee before contacting the account signer.
func (w *Wallet) Sign(ctx context.Context, p *query.Platform, shard uint64, t account.Transaction) (query.Signed, error) {
	return w.QuoteAndSign(ctx, p, shard, t, &t.MaxFee, nil)
}

// EncodeSigned encodes an already verified transaction. Callers verify their
// own signature scheme before entering this common wire and ID path.
func EncodeSigned(t account.Transaction, chain core.ID) (query.Signed, error) {
	if t.Shard == nil || *t.Shard == 0 || len(t.Signature) == 0 {
		return query.Signed{}, fmt.Errorf("signed transaction and shard required")
	}
	call, native := t.Native()
	tx, e := account.Wrap(t, chain)
	if e != nil {
		return query.Signed{}, e
	}
	data, e := account.EncodeTransaction(tx)
	if e != nil {
		return query.Signed{}, e
	}
	kind := transactionKind(t)
	operation := kind
	var amount assetcap.Amount
	if t.IsTransfer() {
		amount, e = t.TransferAmount()
		if e != nil {
			return query.Signed{}, e
		}
	}
	if native {
		operation = strings.ToLower(call.Method[:1]) + call.Method[1:]
		if call.Method == "Transfer" {
			operation = "xtransfer"
		}
		if call.Method == "Register" {
			operation = "candidate"
		}
		amount = call.Amount()
	}
	return query.Signed{ID: hex.EncodeToString([]byte(tx.ID())), Shard: *t.Shard, DstShard: t.Destination(), Kind: kind, Operation: operation, Nonce: t.Nonce, Fee: t.MaxFee, Amount: amount, Data: base64.StdEncoding.EncodeToString(data)}, nil
}

// Transfer builds a transfer on the executing chain, or a cross-shard one
// credited on chain dst when dst is set; to may be the sender itself.
func (w *Wallet) Transfer(to assetcap.Address, amount, fee assetcap.Amount, nonce uint64, dst *uint64) account.Transaction {
	if dst == nil {
		return account.Transaction{Nonce: nonce, MaxFee: fee, Call: account.TransferCall(to, amount)}
	}
	return account.Transaction{Nonce: nonce, MaxFee: fee, Allowance: amount, Call: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: *dst, To: to, Amount: amount})}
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
	return account.Transaction{Nonce: nonce, MaxFee: fee, Call: account.DeployCall(code, gas)}, addr, nil
}

// Call builds a call of function on contract with typed args.
func (w *Wallet) Call(c assetcap.Address, function string, args []any, gas uint64, fee assetcap.Amount, nonce uint64) (account.Transaction, error) {
	if !capcontract.ValidMethod(function) {
		return account.Transaction{}, fmt.Errorf("invalid contract method %q", function)
	}
	raw, err := codec.EncodeArgs(args...)
	return account.Transaction{Nonce: nonce, MaxFee: fee, Call: account.Call{Contract: c, Method: function, Args: raw, GasLimit: gas}}, err
}

func transactionKind(t account.Transaction) string {
	kind := "call"
	if t.IsDeploy() {
		kind = "deploy"
	} else if t.IsPublish() {
		kind = "publish"
	} else if t.IsTransfer() {
		kind = "transfer"
	}
	return kind
}
