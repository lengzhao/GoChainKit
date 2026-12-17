// Package asset provides address derivation, fee encoding and checked arithmetic
// helpers. Optional currency and escrow contracts are defined in cap/asset.
package asset

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"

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
func Add(a, b assetcap.Amount) (assetcap.Amount, error) { return a.Add(b) }

// Home is the shard owning an address among count shards (sharding D5):
// 1 + uint64be(addr[0:8]) mod count. Zero count denotes single-chain mode.
func Home(a assetcap.Address, count uint64) uint64 {
	if count == 0 {
		return 0
	}
	return 1 + binary.BigEndian.Uint64(a[:8])%count
}

// AddUint64 is checked uint64 addition for models with native 64-bit values
// (UTXO outputs), which convert at the cap/asset boundary.
func AddUint64(a, b uint64) (uint64, error) {
	if ^uint64(0)-a < b {
		return 0, assetcap.ErrAmountOverflow
	}
	return a + b, nil
}

// Uint64 narrows an amount for a 64-bit model, refusing larger values.
func Uint64(a assetcap.Amount) (uint64, error) {
	v, ok := a.Uint64()
	if !ok {
		return 0, fmt.Errorf("%w: %s exceeds this model's 64-bit values", assetcap.ErrAmountOverflow, a)
	}
	return v, nil
}

// CoinSuffix marks a command-line amount written in whole coins.
const CoinSuffix = "coin"

// ParseQuantity reads a command-line amount with an explicit unit: plain
// digits are smallest units, as before 128-bit amounts ("1250000000000000000"),
// and a "coin" suffix takes up to 18 decimals ("1.25coin"). A decimal point
// without the suffix is refused, so a coin value is never read as units.
func ParseQuantity(s string) (assetcap.Amount, error) {
	if v, ok := strings.CutSuffix(s, CoinSuffix); ok {
		return assetcap.ParseCoins(v)
	}
	if strings.Contains(s, ".") {
		return assetcap.Amount{}, fmt.Errorf("%w: %q has a decimal point; write smallest units or add the %q suffix", assetcap.ErrAmountSyntax, s, CoinSuffix)
	}
	return assetcap.ParseAmount(s)
}

// Flag is a flag.Value amount parsed by ParseQuantity.
type Flag struct{ assetcap.Amount }

func (f *Flag) Set(s string) (err error) {
	f.Amount, err = ParseQuantity(s)
	return err
}

// Display renders a in both units, e.g. "1250000000000000000 (1.25 coin)".
func Display(a assetcap.Amount) string {
	return a.String() + " (" + a.Coins() + " " + CoinSuffix + ")"
}
