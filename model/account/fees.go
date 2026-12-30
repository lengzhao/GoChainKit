package account

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
)

// Per-chain pricing (protocol.md 各链独立定价): every chain sets its own
// gas price in a table versioned by local height. A block
// uses the entry in force at its own height, so pools recheck when an entry
// takes effect and replay charges what the original block charged. Only the
// executing chain charges: credits of inbound transfers are free, whatever
// the receiving chain's fees became while they were in flight.

// FeeRule is one fee table entry, in force from local height From.
type FeeRule = assetcap.FeeRule

// FeeTable is a chain's fee schedule ordered by From; the first entry starts
// at height 0. An empty table uses the configured schedule.
type FeeTable []FeeRule

func (t FeeTable) validate() error {
	for i, r := range t {
		if i == 0 && r.From != 0 || i > 0 && r.From <= t[i-1].From {
			return fmt.Errorf("fee table must start at height 0 and increase")
		}
	}
	return nil
}

// At returns the entry in force at height.
func (t FeeTable) At(height uint64) FeeRule {
	var f FeeRule
	for _, r := range t {
		if r.From > height {
			break
		}
		f = r
	}
	return f
}

// binding commits the table into the engine's protocol version: fees are
// consensus rules.
func (t FeeTable) binding() string {
	data, _ := wirecodec.Marshal(t)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// feesAt returns the fees of the block env executes; a table with a single
// entry needs no height.
func (e *Engine) feesAt(env model.ExecutionContext) (FeeRule, error) {
	if len(e.fees) <= 1 {
		return e.fees.At(0), nil
	}
	h, ok := env.(model.HeightContext)
	if !ok || env == nil {
		return FeeRule{}, fmt.Errorf("fee table needs the block height")
	}
	return e.fees.At(h.Height()), nil
}

// effectiveGasPrice resolves a zero table entry against the caller's gas schedule.
func effectiveGasPrice(rule FeeRule, fallback assetcap.Amount) assetcap.Amount {
	if !rule.GasPrice.IsZero() {
		return rule.GasPrice
	}
	return fallback
}

// GasPrice resolves a manifest price for the default account schedule.
func GasPrice(price assetcap.Amount) assetcap.Amount {
	if price.IsZero() {
		return DefaultGasSchedule.GasPrice
	}
	return price
}

func (e *Engine) schedule() GasSchedule {
	if e.contracts != nil {
		return e.contracts.gas
	}
	return DefaultGasSchedule
}
func (e *Engine) gasPrice(rule FeeRule) assetcap.Amount {
	return effectiveGasPrice(rule, e.schedule().GasPrice)
}

// staticGasPrice is the gas price when it cannot change with height, for the
// stateless fee check; 0 when the table changes it.
func (e *Engine) staticGasPrice() assetcap.Amount {
	if e.pricing != nil {
		return e.priceParams.Min
	}
	if len(e.fees) > 1 {
		return assetcap.Amount{}
	}
	return e.gasPrice(e.fees.At(0))
}

// MinimumFee quotes the reservation, before refunding unused contract gas.
// The caller supplies the schedule price for rules without an override.
func MinimumFee(t Transaction, rule FeeRule, fallback assetcap.Amount) (assetcap.Amount, error) {
	if t.GasLimit == 0 {
		return assetcap.Amount{}, fmt.Errorf("gas limit required")
	}
	return gasFee(t.GasLimit, effectiveGasPrice(rule, fallback))
}

func gasFee(limit uint64, price assetcap.Amount) (assetcap.Amount, error) {
	fee, err := price.MulUint64(limit)
	if err != nil {
		return assetcap.Amount{}, fmt.Errorf("gas limit times gas price overflows")
	}
	return fee, nil
}

func (e *Engine) checkFee(t Transaction, rule FeeRule) error {
	fallback := e.schedule().GasPrice
	least, err := MinimumFee(t, rule, fallback)
	if err != nil {
		return err
	}
	if t.MaxFee.Less(least) {
		return fmt.Errorf("fee %s below this chain's minimum %s", t.MaxFee, least)
	}
	return nil
}
