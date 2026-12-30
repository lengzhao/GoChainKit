package account

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	wide "math/big"
	"math/bits"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
)

const (
	FeePeriod         uint64 = 60
	targetBPS                = 5000
	stableLowBPS             = 4000
	stableHighBPS            = 10000 - stableLowBPS
	adjustmentDivisor        = 8
	feeKey                   = "account/fees/v1"
	historySize              = 16
)

// FeePolicy is deterministic. Identity commits to the algorithm version;
// parameters and the engine's block gas capacity are bound separately.
type FeePolicy interface {
	Identity() string
	Parameters() FeeParameters
	Adjust(price asset.Amount, average uint64, remainder int64) (asset.Amount, int64, error)
}
type FeeParameters struct {
	Initial         asset.Amount `json:"initial"`
	Min             asset.Amount `json:"min"`
	Max             asset.Amount `json:"max"`
	MaxTransactions uint64       `json:"maxTransactions"`
}
type dynamicPolicy struct{ config FeeParameters }

func (p dynamicPolicy) Identity() string {
	return fmt.Sprintf("load/v2/%d/%d/%d/%d", FeePeriod, stableLowBPS, stableHighBPS, adjustmentDivisor)
}
func (p dynamicPolicy) Parameters() FeeParameters { return p.config }
func (c FeeParameters) validate() error {
	if c.Min.IsZero() || c.Initial.Less(c.Min) || c.Max.Less(c.Initial) || c.MaxTransactions == 0 {
		return errors.New("invalid gas price bounds or transaction capacity")
	}
	return nil
}
func NewDynamicFee(c FeeParameters) (FeePolicy, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	return dynamicPolicy{c}, nil
}

type staticPolicy struct{ config FeeParameters }

func (p staticPolicy) Identity() string          { return "fixed/v1" }
func (p staticPolicy) Parameters() FeeParameters { return p.config }
func (p staticPolicy) Adjust(_ asset.Amount, _ uint64, _ int64) (asset.Amount, int64, error) {
	return p.config.Initial, 0, nil
}
func NewStaticFee(c FeeParameters) (FeePolicy, error) {
	c.Min, c.Max = c.Initial, c.Initial
	if err := c.validate(); err != nil {
		return nil, err
	}
	return staticPolicy{c}, nil
}
func init() {
	pluginkit.Register("fee/dynamic", NewDynamicFee)
	pluginkit.Register("fee/static", NewStaticFee)
}

// Signed quotient truncates toward zero. Carry fractions in units of 1/32000
// of the smallest token unit. Wide intermediates also cover uint128 prices.
func (p dynamicPolicy) Adjust(price asset.Amount, avg uint64, carry int64) (asset.Amount, int64, error) {
	if avg > 10000 {
		return asset.Amount{}, 0, errors.New("invalid utilization")
	}
	// Measure the signed distance from the nearest edge of the stable band.
	var distance int64
	switch {
	case avg < stableLowBPS:
		distance = int64(avg) - stableLowBPS
	case avg > stableHighBPS:
		distance = int64(avg) - stableHighBPS
	default:
		return price, carry, nil
	}
	current := new(wide.Int).SetBytes(price.Bytes())
	delta := new(wide.Int).Mul(current, wide.NewInt(distance))
	delta.Add(delta, wide.NewInt(carry))
	rem := new(wide.Int)
	delta.QuoRem(delta, wide.NewInt(stableLowBPS*adjustmentDivisor), rem)
	current.Add(current, delta)
	if current.Cmp(new(wide.Int).SetBytes(p.config.Min.Bytes())) <= 0 && delta.Sign() <= 0 && rem.Sign() <= 0 {
		return p.config.Min, 0, nil
	}
	if current.Cmp(new(wide.Int).SetBytes(p.config.Max.Bytes())) >= 0 && delta.Sign() >= 0 && rem.Sign() >= 0 {
		return p.config.Max, 0, nil
	}
	v, err := asset.ParseAmount(current.String())
	return v, rem.Int64(), err
}

type feeState struct {
	Height, Count, Used, Load, Sum uint64
	Applied, Price                 asset.Amount
	Remainder                      int64
	History                        []query.FeeChange
}

func ratioBPS(value, limit uint64) uint64 {
	hi, lo := bits.Mul64(value, 10000)
	q, _ := bits.Div64(hi, lo, limit)
	return q
}
func (e *Engine) bindPricing(policy FeePolicy) error {
	if policy == nil {
		return nil
	}
	c := policy.Parameters()
	if err := c.validate(); err != nil {
		return err
	}
	if len(e.fees) > 0 || policy.Identity() == "" {
		return errors.New("fee policy requires identity and excludes height fee table")
	}
	if _, err := c.Max.MulUint64(e.schedule().BlockGas); err != nil {
		return errors.New("maximum block fees overflow")
	}
	b, err := wirecodec.Marshal(struct {
		ID       string
		Config   FeeParameters
		BlockGas uint64
	}{policy.Identity(), c, e.schedule().BlockGas})
	if err != nil {
		return err
	}
	e.priceBinding = fmt.Sprintf("+pricing/%x", sha256.Sum256(b))
	e.pricing = policy
	e.priceParams = c
	return nil
}
func (e *Engine) readPricing(ctx context.Context, s core.StateReader) (feeState, error) {
	var f feeState
	raw, err := s.Get(ctx, []byte(feeKey))
	if err != nil {
		return f, err
	}
	if err = wirecodec.Unmarshal(raw, &f); err != nil {
		return f, err
	}
	if f.Price.Less(e.priceParams.Min) || e.priceParams.Max.Less(f.Price) {
		return f, errors.New("invalid fee state")
	}
	return f, nil
}
func (e *Engine) nextRule(ctx context.Context, s core.StateReader, env model.ExecutionContext) (FeeRule, feeState, error) {
	if e.pricing == nil {
		r, err := e.feesAt(env)
		return r, feeState{}, err
	}
	f, err := e.readPricing(ctx, s)
	if err != nil {
		return FeeRule{}, f, err
	}
	h, ok := env.(model.HeightContext)
	if !ok || f.Height == ^uint64(0) || h.Height() != f.Height+1 {
		return FeeRule{}, f, errors.New("fee state height mismatch")
	}
	return FeeRule{GasPrice: f.Price}, f, nil
}
func (b *blockBatch) settlePricing(ctx context.Context) error {
	e := b.engine
	f := &b.prices
	f.Height++
	f.Count, f.Used = uint64(len(b.receipts)), b.used
	f.Load = max(ratioBPS(f.Count, e.priceParams.MaxTransactions), ratioBPS(f.Used, e.schedule().BlockGas))
	f.Sum += f.Load
	f.Applied = f.Price
	if f.Height%FeePeriod == 0 {
		avg := f.Sum / FeePeriod
		price, rem, err := e.pricing.Adjust(f.Price, avg, f.Remainder)
		if err != nil {
			return err
		}
		if price.Less(e.priceParams.Min) || e.priceParams.Max.Less(price) {
			return errors.New("adjusted price out of bounds")
		}
		f.Price, f.Remainder, f.Sum = price, rem, 0
		f.History = append(f.History, query.FeeChange{From: f.Height + 1, Price: price, Load: avg})
		if len(f.History) > historySize {
			f.History = f.History[1:]
		}
	}
	data, err := wirecodec.Marshal(*f)
	if err != nil {
		return err
	}
	return b.st.Set(ctx, feeKey, data)
}
func (e *Engine) ReadFees(ctx context.Context, s core.StateReader) (query.FeeView, error) {
	var v query.FeeView
	if e.pricing == nil {
		return v, core.ErrNotFound
	}
	f, err := e.readPricing(ctx, s)
	if err != nil {
		return v, err
	}
	if e.shard != nil {
		v.Shard = e.shard.ID
	}
	c := e.priceParams
	v.Height = f.Height
	v.From = f.Height/FeePeriod*FeePeriod + 1
	v.BaseGasPrice, v.AppliedPrice = f.Price, f.Applied
	v.Fees = FeeRule{From: v.From, GasPrice: f.Price}
	v.MinGasPrice, v.MaxGasPrice = c.Min, c.Max
	v.Dynamic = c.Min != c.Max
	v.BlockGasLimit, v.MaxTransactions = e.schedule().BlockGas, c.MaxTransactions
	v.GasUsed, v.Transactions = f.Used, f.Count
	v.Target, v.Load = targetBPS, f.Load
	v.AdjustmentBlocks, v.NextAdjustment = FeePeriod, v.From+FeePeriod-1
	v.History = f.History
	return v, nil
}
