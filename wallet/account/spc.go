package accountwallet

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"errors"
	"slices"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/WalletKit/spc"
)

func SPCAddress(pub []byte) (assetcap.Address, error) {
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pub); err != nil {
		return assetcap.Address{}, err
	}
	return asset.AddressOf(pub), nil
}

type SPCPayment = spc.Payment[account.Transaction, core.ID, assetcap.Amount, query.Signed]

func PrepareSPC(p *query.Platform, shard, nonce uint64, pub []byte, to assetcap.Address, amount assetcap.Amount) (SPCPayment, error) {
	if p == nil {
		return SPCPayment{}, errors.New("missing signing platform")
	}
	t := account.Transaction{Shard: account.ShardID(shard), Nonce: nonce, PublicKey: pub, Call: account.TransferCall(to, amount)}
	return PrepareSPCTransaction(p, t)
}

// PrepareSPCTransaction freezes an unsigned transaction at the quoted fee.
func PrepareSPCTransaction(p *query.Platform, t account.Transaction) (SPCPayment, error) {
	if p == nil || t.Shard == nil || *t.Shard == 0 || len(t.Signature) != 0 {
		return SPCPayment{}, errors.New("unsigned transaction and signing shard required")
	}
	shard := *t.Shard
	if t.IsTransfer() && shard != 1 && !slices.Contains(p.SPCTransferShards, shard) {
		return SPCPayment{}, errors.New("transfer SPC disabled on this shard")
	}
	fee, err := Quote(p, shard, t)
	if err != nil {
		return SPCPayment{}, err
	}
	t.MaxFee = fee
	return spc.Prepare(t, p.ChainID(shard), fee, sealSPC)
}

// sealSPC applies the consensus wire format and checks the native assertion
// against the frozen transaction before deriving its ID.
func sealSPC(t account.Transaction, chain core.ID, assertion spc.Assertion) (query.Signed, error) {
	proof, err := wirecodec.Marshal(assertion)
	if err != nil {
		return query.Signed{}, err
	}
	t.Signature = proof
	if err = t.VerifySPC(chain); err != nil {
		return query.Signed{}, err
	}
	return EncodeSigned(t, chain)
}
