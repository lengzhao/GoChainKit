// Package gateway provides a client for the shard HTTP gateway.
package gateway

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
)

// Gateway is a minimal client of `gochainkit-shard gateway`.
type Gateway struct {
	BaseURL      string
	HTTP         *http.Client
	PollInterval time.Duration // Transfer tracking and balance sampling, default one second.
}

// APIError is a non-2xx gateway or node answer.
type APIError struct {
	Status int
	Code   string
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, strings.TrimSpace(e.Body))
}

func (g *Gateway) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, e := json.Marshal(in)
		if e != nil {
			return e
		}
		body = bytes.NewReader(data)
	}
	req, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(g.BaseURL, "/")+path, body)
	if e != nil {
		return e
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := g.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, e := client.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	data, e := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if e != nil {
		return e
	}
	if resp.StatusCode/100 != 2 {
		var wire struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(data, &wire)
		return &APIError{Status: resp.StatusCode, Code: wire.Error.Code, Body: string(data)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (g *Gateway) Platform(ctx context.Context) (*Platform, error) {
	var in struct {
		Platform   string `json:"platform"`
		ShardCount uint64 `json:"shardCount"`
		Shards     []struct {
			ID        uint64 `json:"id"`
			Network   string `json:"network"`
			Chain     string `json:"chain"`
			Reachable bool   `json:"reachable"`
			Error     string `json:"error"`
		} `json:"shards"`
	}
	if e := g.do(ctx, "GET", "/v1/shards", nil, &in); e != nil {
		return nil, e
	}
	p := &Platform{Platform: in.Platform, ShardCount: in.ShardCount}
	for _, s := range in.Shards {
		if !s.Reachable {
			return nil, fmt.Errorf("shard %d unreachable: %s", s.ID, s.Error)
		}
		var fees struct {
			From uint64    `json:"from"`
			Fees ChainFees `json:"fees"`
		}
		if e := g.do(ctx, "GET", fmt.Sprintf("/v1/fees?shard=%d", s.ID), nil, &fees); e != nil {
			return nil, fmt.Errorf("shard %d fees: %w", s.ID, e)
		}
		fees.Fees.From = fees.From
		p.Shards = append(p.Shards, PlatformShard{ID: s.ID, Network: s.Network, Chain: s.Chain, Fees: fees.Fees})
	}
	return p, p.Validate()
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

// Account reads a's account on shard s through the gateway's per-shard API.
func (g *Gateway) Account(ctx context.Context, s uint64, a assetcap.Address) (AccountState, error) {
	var out AccountState
	e := g.do(ctx, "GET", fmt.Sprintf("/v1/shards/%d/accounts/%s", s, hex.EncodeToString(a[:])), nil, &out)
	out.Shard, out.Coins = s, out.Balance.Coins()
	return out, e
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

func (g *Gateway) Submit(ctx context.Context, s Signed) (Admission, error) {
	var a Admission
	if e := g.do(ctx, "POST", "/v1/transactions", map[string]string{"data": s.Data}, &a); e != nil {
		return a, e
	}
	if a.Status == "confirmed" {
		return a, fmt.Errorf("%w: %s already confirmed in block %s on shard %d; not executed again", ErrDuplicate, a.ID, a.BlockID, s.Shard)
	}
	return a, nil
}

// TxStatus is GET /v1/transactions/{id} on one shard.
type TxStatus struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	BlockID string `json:"blockId,omitempty"`
	Index   uint64 `json:"index,string"`
	Head    string `json:"head,omitempty"`
}

func (g *Gateway) Transaction(ctx context.Context, id string, s uint64) (TxStatus, error) {
	var out TxStatus
	e := g.do(ctx, "GET", "/v1/transactions/"+id+"?shard="+strconv.FormatUint(s, 10), nil, &out)
	return out, e
}

// Receipt adds the canonical transaction location to the common execution receipt.
type Receipt struct {
	ID      string `json:"id"`
	Shard   uint64 `json:"shard"`
	BlockID string `json:"blockId"`
	Index   uint64 `json:"index,string"`
	account.Receipt
	Result any `json:"result,omitempty"` // decoded call output (--result)
}

// Decode sets Result from a successful call's output as type kind.
func (r *Receipt) Decode(kind string) error {
	if kind == "" || r.Status != account.StatusSuccess || r.Output == nil {
		return nil
	}
	var e error
	switch kind {
	case "int64":
		var v int64
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = v
	case "uint64":
		var v uint64
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = v
	case "string":
		var v string
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = v
	case "bool":
		var v bool
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = v
	case "bytes":
		var v []byte
		e = contract.DecodeOutput(r.Output, &v)
		r.Result = hex.EncodeToString(v)
	default:
		return fmt.Errorf("--result %q not in int64|uint64|string|bool|bytes", kind)
	}
	return e
}

func (g *Gateway) Receipt(ctx context.Context, id string, s uint64) (Receipt, error) {
	var in struct {
		ID      string `json:"id"`
		Data    []byte `json:"data"`
		BlockID string `json:"blockId"`
		Index   uint64 `json:"index,string"`
	}
	if e := g.do(ctx, "GET", fmt.Sprintf("/v1/shards/%d/receipts/%s", s, id), nil, &in); e != nil {
		return Receipt{}, e
	}
	out := Receipt{ID: in.ID, Shard: s, BlockID: in.BlockID, Index: in.Index}
	r, err := account.DecodeReceipt(in.Data)
	if err != nil {
		return Receipt{}, err
	}
	out.Receipt = r
	return out, nil
}

// Wait polls until id is confirmed on shard s, then returns its receipt.
func (g *Gateway) Wait(ctx context.Context, id string, s uint64) (Receipt, error) {
	for {
		st, e := g.Transaction(ctx, id, s)
		if e == nil && st.Status == "confirmed" {
			return g.Receipt(ctx, id, s)
		}
		var api *APIError
		if e != nil && !(errors.As(e, &api) && api.Status == http.StatusNotFound) {
			return Receipt{}, e
		}
		select {
		case <-ctx.Done():
			return Receipt{}, fmt.Errorf("transaction %s not confirmed on shard %d: %w", id, s, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// A delegation can mint shares or return principal to the voter. Neither
// outcome is a transfer to the candidate account.
func (g *Gateway) WaitVote(ctx context.Context, id string, call system.Invocation) (system.StakeResult, error) {
	if call.Method != "Delegate" || call.Shard == nil || call.Destination() == nil {
		return system.StakeResult{}, errors.New("cross-shard delegation required")
	}
	path := fmt.Sprintf("/v1/shards/%d/messages/%s", *call.Destination(), id)
	for {
		var v struct {
			Found  bool
			Output []byte
		}
		if err := g.do(ctx, "GET", path, nil, &v); err != nil {
			return system.StakeResult{}, err
		}
		if v.Found {
			var r system.StakeResult
			if err := wirecodec.Unmarshal(v.Output, &r); err != nil {
				return r, err
			}
			if r.Origin != *call.Shard || r.Voter != call.Sender() || r.Candidate != call.Target() || r.Amount != call.Amount() || (r.Status != system.StakeMinted && r.Status != system.StakeCredited) {
				return system.StakeResult{}, fmt.Errorf("inconsistent vote result for %s", id)
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			return system.StakeResult{}, fmt.Errorf("vote %s: %w", id, ctx.Err())
		case <-time.After(500 * time.Millisecond):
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
