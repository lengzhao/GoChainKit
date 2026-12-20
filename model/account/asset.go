package account

import (
	"context"
	"errors"
	"strings"

	"github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	common "github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/model/system"
)

// The VM asset library uses decimal strings. In-process callers may pass
// addresses and uint128 amounts directly without textual conversion.
func (h *host) assetCall(ctx context.Context, caller asset.Address, method string, args capcontract.Arguments) (any, error) {
	var to asset.Address
	var amount asset.Amount
	var err error
	typed := false
	if direct, ok := args.(directArgs); ok && len(direct) > 0 {
		switch direct[0].(type) {
		case asset.Address, asset.Amount:
			typed = true
		}
	}
	if method == "BalanceOf" || method == "Transfer" {
		if typed {
			err = args.Decode(0, &to)
		} else {
			var address string
			if err = args.Decode(0, &address); err == nil {
				to, err = common.ParseAddress(strings.TrimPrefix(address, "contract_"))
			}
		}
		if err != nil {
			return nil, capcontract.ErrRejected
		}
	}
	if method != "BalanceOf" {
		if typed {
			err = args.Decode(args.Len()-1, &amount)
		} else {
			var s string
			if err = args.Decode(args.Len()-1, &s); err == nil {
				amount, err = asset.ParseAmount(s)
			}
		}
		if err != nil || amount.IsZero() {
			return nil, capcontract.ErrRejected
		}
	}
	switch {
	case method == "BalanceOf" && args.Len() == 1:
		amount, _, err = read(ctx, h.state, to)
	case method == "Collect" && args.Len() == 1:
		c := h.invocation
		if caller != c.Contract || c.Tx == nil {
			return nil, capcontract.ErrRejected
		}
		used, e := h.collected.Add(amount)
		if e != nil || c.Allowance.Less(used) {
			return nil, capcontract.ErrRejected
		}
		h.collected = used
		err = system.MoveBalance(ctx, h.state, c.Caller(), caller, amount)
	case method == "Transfer" && args.Len() == 2:
		if h.invocation.Tx == nil && (h.x == nil || h.x.inbound == nil) {
			return nil, capcontract.ErrRejected
		}
		err = system.MoveBalance(ctx, h.state, caller, to, amount)
	default:
		return nil, capcontract.ErrRejected
	}
	if errors.Is(err, system.ErrFunds) {
		return nil, capcontract.ErrRejected
	}
	if typed {
		return amount, err
	}
	return amount.String(), err
}
