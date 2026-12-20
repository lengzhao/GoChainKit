package system

import (
	"context"
	"errors"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/model/execution"
)

var ErrFunds = errors.New("insufficient allowance, balance or account capacity")

func CreditBalance(ctx context.Context, st execution.Store, to asset.Address, amount asset.Amount) error {
	b, n, err := execution.Read(ctx, st, to)
	if err != nil {
		return err
	}
	b, err = b.Add(amount)
	if err != nil {
		return ErrFunds
	}
	return st.Set(ctx, execution.Key(to), execution.EncodeAccount(b, n))
}

func CollectPrincipal(ctx context.Context, st execution.Store, from asset.Address, limit, amount asset.Amount) error {
	if limit.Less(amount) {
		return ErrFunds
	}
	b, n, err := execution.Read(ctx, st, from)
	if err != nil {
		return err
	}
	b, err = b.Sub(amount)
	if err != nil {
		return ErrFunds
	}
	return st.Set(ctx, execution.Key(from), execution.EncodeAccount(b, n))
}

func MoveBalance(ctx context.Context, st execution.Store, from, to asset.Address, amount asset.Amount) error {
	if err := CollectPrincipal(ctx, st, from, amount, amount); err != nil {
		return err
	}
	return CreditBalance(ctx, st, to, amount)
}

var assetMethods = map[string]definition{"Transfer": define[Transfer](1, runAsset), "Collect": define[asset.Amount](1, runAsset), "BalanceOf": define[asset.Address](1, runAsset)}

func runAsset(ctx context.Context, e *Engine, c *execution.Context, t Invocation, r execution.Result) (execution.Result, error) {
	switch a := t.Args.(type) {
	case *Transfer:
		if !c.Prepaid.IsZero() {
			if c.Prepaid != a.Amount {
				return r, ErrFunds
			}
			return r, CreditBalance(ctx, c.Store, a.To, a.Amount)
		}
		return r, MoveBalance(ctx, c.Store, c.Caller(), a.To, a.Amount)
	case *asset.Address:
		b, _, err := execution.Read(ctx, c.Store, *a)
		r.Receipt.Output = b.Bytes()
		return r, err
	default:
		return r, ErrFunds
	}
}
