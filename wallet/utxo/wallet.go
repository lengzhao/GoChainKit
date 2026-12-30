// Package wallet signs UTXO transfers locally; the node never receives keys.
package wallet

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	utxoapi "github.com/lengzhao/GoChainKit/cap/query/utxo"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/jsoncodec"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/utxo"
	suite "github.com/lengzhao/WalletKit/keystore/ed25519"
	rawsign "github.com/lengzhao/WalletKit/signer/raw"
)

type Signed struct {
	ID   string `json:"id"`
	Data []byte `json:"data"`
}

// Open borrows one validated store key for a command. Call close after use.
func Open(ctx context.Context, store keycap.Store, id keycap.ID) (rawsign.Key, func(), error) {
	key, err := suite.Load(ctx, store, id)
	if err != nil {
		return rawsign.Key{}, nil, err
	}
	signer, err := rawsign.Local(key)
	if err != nil {
		clear(key)
		return rawsign.Key{}, nil, err
	}
	return signer, func() { clear(key) }, nil
}

// SignEncoded signs an explicitly constructed transaction offline. It performs
// stateless validation; input existence, ownership and maturity require a node.
func SignEncoded(key ed25519.PrivateKey, data []byte) (Signed, error) {
	s, err := rawsign.Local(key)
	if err != nil {
		return Signed{}, err
	}
	return SignEncodedWith(context.Background(), s, data)
}

// SignEncodedWith uses the same signer for all inputs of an offline transaction.
func SignEncodedWith(ctx context.Context, key rawsign.Key, data []byte) (Signed, error) {
	if len(data) > 1<<20 {
		return Signed{}, fmt.Errorf("transaction too large")
	}
	var raw utxo.Transaction
	if err := jsoncodec.Strict(data, &raw); err != nil {
		return Signed{}, err
	}
	keys := make([]rawsign.Key, len(raw.Inputs))
	for i := range keys {
		keys[i] = key
	}
	if err := raw.SignWith(ctx, keys...); err != nil {
		return Signed{}, err
	}
	return encodeSigned(raw)
}

func encodeSigned(raw utxo.Transaction) (Signed, error) {
	tx, err := utxo.Wrap(raw)
	if err != nil {
		return Signed{}, err
	}
	encoded, err := wirecodec.Marshal(raw)
	return Signed{ID: hex.EncodeToString([]byte(tx.ID())), Data: encoded}, err
}

// BuildTransfer uses ordered, confirmed spendable coins; change returns to the
// signing key. Amount and fee are integer base units, with checked arithmetic.
func BuildTransfer(network string, key ed25519.PrivateKey, to assetcap.Address, amount, fee uint64, coins []utxoapi.UTXOWireCoin) (Signed, error) {
	s, err := rawsign.Local(key)
	if err != nil {
		return Signed{}, err
	}
	return BuildTransferWith(context.Background(), network, s, to, amount, fee, coins)
}

// BuildTransferWith binds change and input signatures to the same key.
func BuildTransferWith(ctx context.Context, network string, key rawsign.Key, to assetcap.Address, amount, fee uint64, coins []utxoapi.UTXOWireCoin) (Signed, error) {
	if len(key.PublicKey) != ed25519.PublicKeySize || amount == 0 {
		return Signed{}, fmt.Errorf("valid key and positive amount required")
	}
	required, err := asset.AddUint64(amount, fee)
	if err != nil {
		return Signed{}, err
	}
	raw := utxo.Transaction{Network: network, Outputs: []utxo.Output{{To: to, Amount: amount}}}
	var sum uint64
	var keys []rawsign.Key
	for _, coin := range coins {
		if !coin.Spendable {
			continue
		}
		id, err := hex.DecodeString(coin.TransactionID)
		if err != nil || len(id) != 32 || coin.Amount == 0 {
			return Signed{}, fmt.Errorf("invalid coin response")
		}
		var point utxo.Outpoint
		copy(point.TransactionID[:], id)
		point.Index = coin.Index
		raw.Inputs = append(raw.Inputs, utxo.Input{Previous: point})
		keys = append(keys, key)
		if len(keys) > 128 {
			return Signed{}, fmt.Errorf("too many inputs; consolidate coins")
		}
		sum, err = asset.AddUint64(sum, coin.Amount)
		if err != nil {
			return Signed{}, err
		}
		if sum >= required {
			break
		}
	}
	if sum < required {
		return Signed{}, fmt.Errorf("insufficient spendable funds: have %d, need %d", sum, required)
	}
	if sum > required {
		raw.Outputs = append(raw.Outputs, utxo.Output{To: asset.AddressOf(key.PublicKey), Amount: sum - required})
	}
	if err = raw.SignWith(ctx, keys...); err != nil {
		return Signed{}, err
	}
	return encodeSigned(raw)
}
