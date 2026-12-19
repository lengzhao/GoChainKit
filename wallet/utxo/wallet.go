// Package wallet signs UTXO transfers locally; the node never receives keys.
package wallet

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	utxoapi "github.com/lengzhao/GoChainKit/cap/query/utxo"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/jsoncodec"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/utxo"
)

type Signed struct {
	ID   string `json:"id"`
	Data []byte `json:"data"`
}

// SignEncoded signs an explicitly constructed transaction offline. It performs
// stateless validation; input existence, ownership and maturity require a node.
func SignEncoded(key ed25519.PrivateKey, data []byte) (Signed, error) {
	if len(data) > 1<<20 {
		return Signed{}, fmt.Errorf("transaction too large")
	}
	var raw utxo.Transaction
	if err := jsoncodec.Strict(data, &raw); err != nil {
		return Signed{}, err
	}
	keys := make([]ed25519.PrivateKey, len(raw.Inputs))
	for i := range keys {
		keys[i] = key
	}
	if err := raw.Sign(keys...); err != nil {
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
	if len(key) != ed25519.PrivateKeySize || !bytes.Equal(ed25519.NewKeyFromSeed(key[:32]), key) || amount == 0 {
		return Signed{}, fmt.Errorf("valid key and positive amount required")
	}
	required, err := asset.AddUint64(amount, fee)
	if err != nil {
		return Signed{}, err
	}
	raw := utxo.Transaction{Network: network, Outputs: []utxo.Output{{To: to, Amount: amount}}}
	var sum uint64
	var keys []ed25519.PrivateKey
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
		raw.Outputs = append(raw.Outputs, utxo.Output{To: asset.AddressOf(key[32:]), Amount: sum - required})
	}
	if err = raw.Sign(keys...); err != nil {
		return Signed{}, err
	}
	return encodeSigned(raw)
}
