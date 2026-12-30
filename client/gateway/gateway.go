// Package gateway provides a client for the shard HTTP gateway.
package gateway

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/client/httpapi"
)

// Gateway is a minimal client of `gochainkit-shard gateway`.
type Gateway struct {
	BaseURL      string
	HTTP         *http.Client
	PollInterval time.Duration // Transfer tracking and balance sampling, default one second.
}

func (g *Gateway) do(ctx context.Context, method, path string, in, out any) error {
	c := httpapi.Client{BaseURL: g.BaseURL, HTTP: g.HTTP}
	return c.Request(ctx, method, path, in, out)
}
func (g *Gateway) Platform(ctx context.Context) (*query.Platform, error) {
	return g.SigningPlatform(ctx, 0)
}

// SigningPlatform gets the topology and just the payer's chain and fees.
// Unreachable neighbors must not prevent a recovery transaction.
func (g *Gateway) SigningPlatform(ctx context.Context, payer uint64) (*query.Platform, error) {
	var in struct {
		Platform   string              `json:"platform"`
		ShardCount uint64              `json:"shardCount"`
		Shards     []query.ShardStatus `json:"shards"`
	}
	if e := g.do(ctx, "GET", "/v1/shards", nil, &in); e != nil {
		return nil, e
	}
	p := &query.Platform{Platform: in.Platform, ShardCount: in.ShardCount}
	for _, s := range in.Shards {
		if s.SPCTransfers && s.ID > 1 {
			p.SPCTransferShards = append(p.SPCTransferShards, s.ID)
		}
		if payer != 0 && s.ID != payer {
			p.Shards = append(p.Shards, query.PlatformShard{ID: s.ID, Network: s.Network})
			continue
		}
		if !s.Reachable {
			return nil, fmt.Errorf("shard %d unreachable: %s", s.ID, s.Error)
		}
		var fees query.FeeView
		if e := g.do(ctx, "GET", fmt.Sprintf("/v1/fees?shard=%d", s.ID), nil, &fees); e != nil {
			return nil, fmt.Errorf("shard %d fees: %w", s.ID, e)
		}
		if fees.Shard != 0 && fees.Shard != s.ID || s.DynamicFee && (!fees.Dynamic || fees.Shard != s.ID || fees.At == "" || fees.BaseGasPrice != fees.Fees.GasPrice || fees.BaseGasPrice.IsZero() || fees.MaxGasPrice.Less(fees.BaseGasPrice)) {
			return nil, fmt.Errorf("invalid fee response for shard %d", s.ID)
		}
		if !fees.Dynamic {
			fees.MaxGasPrice = assetcap.Amount{}
		}
		fees.Fees.From = fees.From
		p.Shards = append(p.Shards, query.PlatformShard{ID: s.ID, Network: s.Network, Chain: s.Chain, Fees: fees.Fees, MaxGasPrice: fees.MaxGasPrice, Publication: s.Publication})
	}
	return p, p.ValidateForSigning(payer)
}

// AccountState is one chain's GET /v1/accounts/{address}.
type AccountState struct {
	Address string          `json:"address"`
	Shard   uint64          `json:"shard"`
	Balance assetcap.Amount `json:"balance"`
	// Coins is Balance in coins (10^18 smallest units each), for display.
	Coins string `json:"balanceCoins,omitempty"`
	Nonce uint64 `json:"nonce,string"`
	At    string `json:"at"`
}

// shardRead verifies the gateway routing header even when the node payload
// has no shard field.
func (g *Gateway) shardRead(ctx context.Context, s uint64, path string, out any) error {
	id := strconv.FormatUint(s, 10)
	c := httpapi.Client{BaseURL: g.BaseURL, HTTP: g.HTTP}
	return c.RequestChecked(ctx, http.MethodGet, "/v1/shards/"+id+path, nil, out, func(h http.Header) error {
		values := h.Values("X-Shard")
		if len(values) != 1 || values[0] != id {
			return fmt.Errorf("expected X-Shard %s, got %q", id, values)
		}
		return nil
	})
}

// Account reads a's account on shard s through the gateway's per-shard API.
func (g *Gateway) Account(ctx context.Context, s uint64, a assetcap.Address) (AccountState, error) {
	var out AccountState
	address := hex.EncodeToString(a[:])
	if err := g.shardRead(ctx, s, "/accounts/"+address, &out); err != nil {
		return AccountState{}, err
	}
	if !strings.EqualFold(out.Address, address) || (out.Shard != 0 && out.Shard != s) {
		return AccountState{}, fmt.Errorf("account address or shard mismatch")
	}
	out.Shard, out.Coins = s, out.Balance.Coins()
	return out, nil
}

// Admission is the node's answer to a submission.
type Admission struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	BlockID string `json:"blockId,omitempty"`
}

// ErrDuplicate reports a submission of an already confirmed transaction: the
// node answers idempotently and the transaction is not executed again.
var ErrDuplicate = errors.New("duplicate transaction")

func (g *Gateway) Submit(ctx context.Context, s query.Signed) (Admission, error) {
	var a Admission
	if e := g.do(ctx, "POST", "/v1/transactions", map[string]string{"data": s.Data}, &a); e != nil {
		return a, e
	}
	if s.ID == "" || !strings.EqualFold(a.ID, s.ID) {
		return Admission{}, fmt.Errorf("admission transaction ID mismatch")
	}
	if a.Status == "confirmed" {
		return a, fmt.Errorf("%w: %s already confirmed in block %s on shard %d; not executed again", ErrDuplicate, a.ID, a.BlockID, s.Shard)
	}
	return a, nil
}

// TxStatus is GET /v1/transactions/{id} on one shard.
type TxStatus struct {
	PendingReason string `json:"pendingReason,omitempty"`
	ID            string `json:"id"`
	Status        string `json:"status"`
	BlockID       string `json:"blockId,omitempty"`
	Index         uint64 `json:"index,string"`
	Head          string `json:"head,omitempty"`
}

func (g *Gateway) Transaction(ctx context.Context, id string, s uint64) (TxStatus, error) {
	var out TxStatus
	e := g.do(ctx, "GET", "/v1/transactions/"+id+"?shard="+strconv.FormatUint(s, 10), nil, &out)
	if e == nil && (id == "" || !strings.EqualFold(out.ID, id)) {
		return TxStatus{}, fmt.Errorf("transaction ID mismatch")
	}
	return out, e
}

// RawReceipt carries the model-specific payload without interpreting it.
type RawReceipt struct {
	ID      string `json:"id"`
	Data    []byte `json:"data"`
	BlockID string `json:"blockId"`
	Index   uint64 `json:"index,string"`
	Shard   uint64 `json:"shard"`
}

func (g *Gateway) Receipt(ctx context.Context, id string, s uint64) (RawReceipt, error) {
	var in RawReceipt
	if err := g.shardRead(ctx, s, "/receipts/"+id, &in); err != nil {
		return RawReceipt{}, err
	}
	if id == "" || !strings.EqualFold(in.ID, id) || (in.Shard != 0 && in.Shard != s) {
		return RawReceipt{}, fmt.Errorf("receipt transaction or shard mismatch")
	}
	in.Shard = s
	return in, nil
}

// Wait polls until id is confirmed on shard s, then returns its receipt.
func (g *Gateway) Wait(ctx context.Context, id string, s uint64) (RawReceipt, error) {
	delay := g.PollInterval
	if delay <= 0 {
		delay = 500 * time.Millisecond
	}
	failures := 0
	for {
		st, e := g.Transaction(ctx, id, s)
		var api *httpapi.APIError
		if errors.As(e, &api) && api.Status == http.StatusNotFound {
			e = nil
		}
		retry := httpapi.Ambiguous(e)
		if e == nil && st.Status == "confirmed" {
			var receipt RawReceipt
			receipt, e = g.Receipt(ctx, id, s)
			if e == nil {
				if st.BlockID != "" && receipt.BlockID == st.BlockID && receipt.Index == st.Index {
					return receipt, nil
				}
				e = errors.New("transaction location changed before receipt query")
				retry = true
			} else {
				retry = httpapi.Ambiguous(e) || (errors.As(e, &api) && api.Status == http.StatusNotFound)
			}
		}
		if e != nil {
			failures++
			if !retry || failures >= 3 {
				return RawReceipt{}, fmt.Errorf("transaction %s on shard %d: %w", id, s, e)
			}
		} else {
			failures = 0
		}
		select {
		case <-ctx.Done():
			return RawReceipt{}, fmt.Errorf("transaction %s not confirmed on shard %d: %w", id, s, ctx.Err())
		case <-time.After(delay):
		}
	}
}

func (g *Gateway) interval() time.Duration {
	if g.PollInterval > 0 {
		return g.PollInterval
	}
	return time.Second
}
func (g *Gateway) Query(ctx context.Context, path string, out any) error {
	return g.do(ctx, "GET", path, nil, out)
}

// ContractView executes a read on exactly one shard.
func (g *Gateway) ContractView(ctx context.Context, shard uint64, at string, in, out any) error {
	path := fmt.Sprintf("/v1/shards/%d/contracts/query", shard)
	if at != "" {
		path += "?at=" + url.QueryEscape(at)
	}
	return g.do(ctx, "POST", path, in, out)
}

// SubmitWithLookup sends once. On ambiguous failure, reconcile by ID on the original
// shard with a separate bounded read, even if the submit deadline expired.
func (g *Gateway) SubmitWithLookup(ctx context.Context, s query.Signed) (Admission, error) {
	a, err := g.Submit(ctx, s)
	if !httpapi.Ambiguous(err) || s.Shard == 0 {
		return a, err
	}
	c := httpapi.Client{BaseURL: g.BaseURL, HTTP: g.HTTP}
	status, block, e := c.Reconcile(ctx, s.ID, s.Data, s.Shard, err)
	if e != nil {
		return Admission{}, e
	}
	return Admission{ID: s.ID, Status: status, BlockID: block}, nil
}
