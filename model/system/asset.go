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

// collectInto atomically debits a grant inside the surrounding transaction.
// A nil destination settles principal directly into a vault, burn or outbox.
// Only the dispatcher can request that settlement.
func collectInto(ctx context.Context, st execution.Store, from asset.Address, limit, amount asset.Amount, to *asset.Address) error {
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
	if err := st.Set(ctx, execution.Key(from), execution.EncodeAccount(b, n)); err != nil {
		return err
	}
	if to != nil {
		return CreditBalance(ctx, st, *to, amount)
	}
	return nil
}

// AssetCall is the typed entry for a child frame. The host authenticates
// caller and supplies the root grant. Collect never accepts a payee.
func AssetCall(ctx context.Context, st store, caller asset.Address, root *execution.Context, used *asset.Amount, method string, to asset.Address, amount asset.Amount) (asset.Amount, error) {
	switch method {
	case "BalanceOf":
		b, _, err := execution.Read(ctx, st, to)
		return b, err
	case "Transfer":
		return amount, collectInto(ctx, st, caller, amount, amount, &to)
	case "Collect":
		if root == nil || used == nil || caller != root.Contract || root.Tx == nil {
			return asset.Amount{}, ErrFunds
		}
		next, err := used.Add(amount)
		if err != nil || root.Allowance.Less(next) {
			return asset.Amount{}, ErrFunds
		}
		if err = collectInto(ctx, st, root.Caller(), root.Allowance, amount, &caller); err != nil {
			return asset.Amount{}, err
		}
		*used = next
		return amount, nil
	}
	return asset.Amount{}, ErrFunds
}

var assetMethods = map[string]definition{
	"ObjectBalanceOf": define[string](100, runAsset, Ledger|NestedOnly|View),
	"DepositToObject": define[struct {
		ID     string
		Amount asset.Amount
	}](200, runAsset, Ledger|NestedOnly),
	"ObjectWithdraw": define[struct {
		ID     string
		To     asset.Address
		Amount asset.Amount
	}](200, runAsset, Ledger|NestedOnly),
	"Transfer":  define[Transfer](1, runAsset, Ledger),
	"Collect":   define[asset.Amount](1, runAsset, Ledger|NestedOnly),
	"BalanceOf": define[asset.Address](1, runAsset, Ledger|View),
}

func runAsset(ctx context.Context, e *Engine, c *execution.Context, t Invocation, r execution.Result) (execution.Result, error) {
	switch a := t.Args.(type) {
	case *Transfer:
		if !c.Prepaid.IsZero() {
			if c.Prepaid != a.Amount {
				return r, ErrFunds
			}
			return r, CreditBalance(ctx, c.Store, a.To, a.Amount)
		}
		_, err := AssetCall(ctx, c.Store, c.Caller(), c, nil, t.Method, a.To, a.Amount)
		return r, err
	case *asset.Address:
		b, err := AssetCall(ctx, c.Store, c.Caller(), c, nil, t.Method, *a, asset.Amount{})
		r.Receipt.Output = b.Bytes()
		return r, err
	default:
		return r, ErrFunds
	}
}

// DebitObjectDeposit moves the calling contract's own principal into its
// object in the same journal. It never consumes the transaction grant.
func DebitObjectDeposit(ctx context.Context, st execution.Store, caller asset.Address, amount asset.Amount) error {
	return collectInto(ctx, st, caller, amount, amount, nil)
}
