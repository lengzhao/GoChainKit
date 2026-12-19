package account

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/internal/wirecodec"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"
)

// Per-chain pricing (protocol.md 各链独立定价): every chain sets its own
// minimum fees and gas price in a table versioned by local height. A block
// uses the entry in force at its own height, so pools recheck when an entry
// takes effect and replay charges what the original block charged. Only the
// executing chain charges: credits of inbound transfers are free, whatever
// the receiving chain's fees became while they were in flight.

// FeeRule is one fee table entry, in force from local height From.
type FeeRule = execution.FeeRule

// FeeTable is a chain's fee schedule ordered by From; the first entry starts
// at height 0. An empty table charges no minimum.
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

func (e *Engine) gasPrice(rule FeeRule) assetcap.Amount {
	return effectiveGasPrice(rule, e.contracts.gas.GasPrice)
}

// staticGasPrice is the gas price when it cannot change with height, for the
// stateless fee check; 0 when the table changes it.
func (e *Engine) staticGasPrice() assetcap.Amount {
	if len(e.fees) > 1 {
		return assetcap.Amount{}
	}
	return e.gasPrice(e.fees.At(0))
}

// MinimumFee quotes the reservation, before refunding unused contract gas.
// The caller supplies the schedule price for rules without an override.
func MinimumFee(t Transaction, rule FeeRule, fallback assetcap.Amount) (assetcap.Amount, error) {
	return minimumFee(t, nil, rule, fallback)
}

// Admission already decoded the native invocation during preparation.
func minimumFee(t Transaction, native *system.Invocation, rule FeeRule, fallback assetcap.Amount) (assetcap.Amount, error) {
	if native != nil {
		return native.MinimumFee(rule), nil
	}
	switch t.Kind {
	case KindTransfer:
		return rule.Transfer, nil
	case KindCall:
		p, ok := t.Payload.(*CallPayload)
		if !ok || p == nil {
			return assetcap.Amount{}, fmt.Errorf("expected call payload")
		}
		if t.nativeAddress() {
			call, err := t.decodeNative()
			if err != nil {
				return assetcap.Amount{}, err
			}
			return call.MinimumFee(rule), nil
		}
		return gasFee(p.GasLimit, effectiveGasPrice(rule, fallback))
	case KindDeploy:
		p, ok := t.Payload.(*DeployPayload)
		if !ok || p == nil {
			return assetcap.Amount{}, fmt.Errorf("expected deploy payload")
		}
		return gasFee(p.GasLimit, effectiveGasPrice(rule, fallback))
	default:
		return assetcap.Amount{}, fmt.Errorf("no quote for kind %d", t.Kind)
	}
}

func gasFee(limit uint64, price assetcap.Amount) (assetcap.Amount, error) {
	fee, err := price.MulUint64(limit)
	if err != nil {
		return assetcap.Amount{}, fmt.Errorf("gas limit times gas price overflows")
	}
	return fee, nil
}

func (e *Engine) checkFee(t Transaction, native *system.Invocation, rule FeeRule) error {
	var fallback assetcap.Amount
	if e.contracts != nil {
		fallback = e.contracts.gas.GasPrice
	}
	least, err := minimumFee(t, native, rule, fallback)
	if err != nil {
		return err
	}
	if t.Fee.Less(least) {
		return fmt.Errorf("fee %s below this chain's minimum %s", t.Fee, least)
	}
	return nil
}
