// Package asset provides address derivation, fee encoding and checked arithmetic
// helpers. Optional currency and escrow contracts are defined in cap/asset.
package asset

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
)

func AddressOf(publicKey []byte) assetcap.Address { return sha256.Sum256(publicKey) }

// Fees reads the block fee effect: one 16-byte amount.
func Fees(change model.Transition) (assetcap.Amount, error) {
	var total assetcap.Amount
	found := false
	for _, effect := range change.Effects {
		if effect.Kind == assetcap.FeeEffect {
			v, err := assetcap.AmountFromBytes(effect.Data)
			if found || err != nil {
				return assetcap.Amount{}, fmt.Errorf("invalid fee effect")
			}
			total, found = v, true
		}
	}
	return total, nil
}
func Fee(value assetcap.Amount) model.Effect {
	return model.Effect{Kind: assetcap.FeeEffect, Data: value.Bytes()}
}

// AddUint64 is checked uint64 addition for models with native 64-bit values
// (UTXO outputs), which convert at the cap/asset boundary.
func AddUint64(a, b uint64) (uint64, error) {
	if ^uint64(0)-a < b {
		return 0, assetcap.ErrAmountOverflow
	}
	return a + b, nil
}

func ParseAddress(raw string) (assetcap.Address, error) {
	var address assetcap.Address
	data, err := hex.DecodeString(raw)
	if err != nil || len(data) != 32 {
		return address, fmt.Errorf("address must be 64 hex characters")
	}
	copy(address[:], data)
	return address, nil
}
