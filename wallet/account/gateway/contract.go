package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"github.com/lengzhao/GoChainKit/cap/asset"
	q "github.com/lengzhao/GoChainKit/cap/query/account"
	accountclient "github.com/lengzhao/GoChainKit/client/account"
	"github.com/lengzhao/GoChainKit/model/account"
	gck "github.com/lengzhao/GoChainKit/wallet/account"
	walletkit "github.com/lengzhao/WalletKit"
)

// ErrContractNotFound indicates missing contract metadata at the shard tip.
var ErrContractNotFound = errors.New("contract not found")

func (g *Gateway) Contract(ctx context.Context, shard uint64, address asset.Address, at string) (gck.Contract, error) {
	client := g.client()
	get := func(ctx context.Context, path string, out any) error {
		err := client.Query(ctx, fmt.Sprintf("/v1/shards/%d/%s", shard, path), out)
		var api *APIError
		if at == "" && path == fmt.Sprintf("contracts/%x", address[:]) && errors.As(err, &api) && api.Status == 404 && api.Code == "not_found" {
			return fmt.Errorf("%w: %w", ErrContractNotFound, err)
		}
		return err
	}
	v, err := accountclient.LoadContract(ctx, get, shard, address, at)
	if err != nil {
		return gck.Contract{}, err
	}
	return gck.Contract{Shard: shard, At: v.At, Height: v.Height, Meta: v.Meta, Source: v.Source, ABI: v.ABI}, nil
}

func (g *Gateway) Query(ctx context.Context, c gck.Contract, gas uint64, name string, params ...json.RawMessage) (any, q.Receipt, error) {
	var out struct {
		At     string
		Result q.Receipt
	}
	f, e := c.Function(name)
	if e != nil {
		return nil, out.Result, e
	}
	if !f.View || gas == 0 || c.At == "" {
		return nil, out.Result, errors.New("anchored view and gas required")
	}
	if _, e = f.Encode(params); e != nil {
		return nil, out.Result, e
	}
	in := struct {
		Address, Method string
		GasLimit        uint64
		Params          []json.RawMessage
	}{c.Meta.Address, name, gas, params}
	if e = g.client().ContractView(ctx, c.Shard, c.At, in, &out); e != nil {
		return nil, out.Result, e
	}
	if out.At != c.At || out.Result.Status != account.StatusSuccess {
		return nil, out.Result, fmt.Errorf("view at %q returned %q", out.At, out.Result.Status)
	}
	v, e := f.Decode(out.Result.Output)
	return v, out.Result, e
}

// ContractBalance reads the contract account at the verified snapshot.
func (g *Gateway) ContractBalance(ctx context.Context, c gck.Contract) (string, error) {
	a, err := gck.ParseAddress(c.Meta.Address)
	if err != nil || c.At == "" {
		return "", errors.New("invalid contract snapshot")
	}
	var v struct {
		At, Address string
		Balance     *asset.Amount
		Shard       *uint64
	}
	path := fmt.Sprintf("/v1/shards/%d/accounts/%x?at=%s", c.Shard, a[:], url.QueryEscape(c.At))
	if err := g.client().Query(ctx, path, &v); err != nil {
		return "", err
	}
	if v.At != c.At || v.Address != c.Meta.Address || v.Balance == nil || v.Shard != nil && *v.Shard != c.Shard {
		return "", errors.New("contract balance snapshot mismatch")
	}
	return v.Balance.String(), nil
}

// CheckPublication only treats a missing contract record as an available address.
// A missing ABI or source at an existing address must never enable a retry.
func (g *Gateway) CheckPublication(ctx context.Context, t gck.Tx) error {
	if t.Kind != gck.KindPublish || t.Shard == nil {
		return walletkit.ErrUnauthorized
	}
	pub, err := account.DecodePublish(t.Args)
	if err != nil {
		return err
	}
	addr := pub.Address()
	var c gck.Contract
	path := fmt.Sprintf("/v1/shards/%d/contracts/%x", *t.Shard, addr[:])
	if err = g.client().Query(ctx, path, &c); err != nil {
		if api, ok := err.(*APIError); ok && api.Status == 404 && api.Code == "not_found" {
			return nil
		}
		return err
	}
	if c.At == "" || c.Meta.Address != fmt.Sprintf("%x", addr[:]) {
		return fmt.Errorf("contract address or anchor mismatch")
	}
	return fmt.Errorf("合约已存在 %s，交易 %s，结算高度 %d，拒绝码 %d", c.Meta.Status, c.Meta.Transaction, c.Meta.Due, c.Meta.Code)
}
