package accountwallet

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/hex"
	"errors"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
)

func SPCAddress(pub []byte) (assetcap.Address, error) {
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pub); err != nil {
		return assetcap.Address{}, err
	}
	return asset.AddressOf(pub), nil
}

type SPCPayment struct {
	account.SPCDisplay
	Fee   assetcap.Amount
	tx    account.Transaction
	chain core.ID
}

func PrepareSPC(p *query.Platform, shard, nonce uint64, pub []byte, to assetcap.Address, amount assetcap.Amount) (SPCPayment, error) {
	if p == nil {
		return SPCPayment{}, errors.New("missing signing platform")
	}
	t := account.Transaction{Shard: account.ShardID(shard), Nonce: nonce, PublicKey: bytes.Clone(pub), Call: account.TransferCall(to, amount)}
	fee, err := Quote(p, shard, t)
	if err != nil {
		return SPCPayment{}, err
	}
	t.MaxFee = fee
	chain := p.ChainID(shard)
	d, err := t.SPC(chain)
	if err != nil {
		return SPCPayment{}, err
	}
	return SPCPayment{SPCDisplay: d, Fee: fee, tx: t, chain: chain}, nil
}

func (p SPCPayment) Finish(authenticatorData, clientDataJSON, signature []byte) (query.Signed, error) {
	t := p.tx
	proof, err := wirecodec.Marshal(account.SPCAssertion{AuthenticatorData: authenticatorData, ClientDataJSON: clientDataJSON, Signature: signature})
	if err != nil {
		return query.Signed{}, err
	}
	t.Signature = proof
	if err = t.VerifySPC(p.chain); err != nil {
		return query.Signed{}, err
	}
	tx, err := account.Wrap(t, p.chain)
	if err != nil {
		return query.Signed{}, err
	}
	data, err := wirecodec.Marshal(t)
	if err != nil {
		return query.Signed{}, err
	}
	amount, err := t.TransferAmount()
	if err != nil {
		return query.Signed{}, err
	}
	return query.Signed{ID: hex.EncodeToString([]byte(tx.ID())), Shard: *t.Shard, Kind: "transfer", Operation: "transfer", Nonce: t.Nonce, Fee: t.MaxFee, Amount: amount, Data: base64.StdEncoding.EncodeToString(data)}, nil
}
