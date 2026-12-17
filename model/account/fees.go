package account

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	"github.com/lengzhao/GoChainKit/cap/model"
)

// Per-chain pricing (protocol.md 各链独立定价): every chain sets its own
// minimum fees and gas price in a table versioned by local height. A block
// uses the entry in force at its own height, so pools recheck when an entry
// takes effect and replay charges what the original block charged. Only the
// executing chain charges: credits of inbound transfers are free, whatever
// the receiving chain's fees became while they were in flight.

// FeeRule is one fee table entry, in force from local height From.
type FeeRule struct {
	From uint64 `json:"from"`
	// Transfer and CrossTransfer are the minimum Fee of a local and of a
	// cross-shard transfer; zero means no minimum.
	Transfer      assetcap.Amount `json:"transfer"`
	CrossTransfer assetcap.Amount `json:"crossTransfer"`
	// GasPrice prices contract gas in smallest units per gas; zero keeps the
	// gas schedule's price.
	GasPrice assetcap.Amount `json:"gasPrice"`
}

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
	data, _ := json.Marshal(t)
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

// gasPrice is the contract gas price under rule.
func (e *Engine) gasPrice(rule FeeRule) assetcap.Amount {
	if !rule.GasPrice.IsZero() {
		return rule.GasPrice
	}
	return e.contracts.gas.GasPrice
}

// staticGasPrice is the gas price when it cannot change with height, for the
// stateless fee check; 0 when the table changes it.
func (e *Engine) staticGasPrice() assetcap.Amount {
	if len(e.fees) > 1 {
		return assetcap.Amount{}
	}
	return e.gasPrice(e.fees.At(0))
}

// checkFee rejects a transaction paying less than rule requires.
func (e *Engine) checkFee(t Transaction, rule FeeRule) error {
	var least assetcap.Amount
	switch {
	case t.isContract():
		var err error
		if least, err = e.gasPrice(rule).MulUint64(t.GasLimit); err != nil {
			return fmt.Errorf("gas limit times gas price overflows")
		}
	case t.Kind == KindXTransfer, t.Kind == KindDelegate && t.DstShard != nil:
		least = rule.CrossTransfer
	case t.Kind == KindTransfer, t.Kind == KindCreateShard, t.isVault():
		least = rule.Transfer
	}
	if t.Fee.Less(least) {
		return fmt.Errorf("fee %s below this chain's minimum %s", t.Fee, least)
	}
	return nil
}
