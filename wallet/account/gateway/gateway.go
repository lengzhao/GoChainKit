package gateway

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	accountclient "github.com/lengzhao/GoChainKit/client/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/client/httpapi"
	"github.com/lengzhao/GoChainKit/model/account"
	gck "github.com/lengzhao/GoChainKit/wallet/account"
)

// Gateway adapts the shard gateway client to WalletKit intents and receipts.
type Gateway struct {
	Base string
	HTTP *http.Client // nil uses a 30 second timeout
}

type APIError = httpapi.APIError
type Admission = gateway.Admission

var defaultClient = &http.Client{Timeout: 30 * time.Second}

func (g *Gateway) client() *gateway.Gateway {
	c := g.HTTP
	if c == nil {
		c = defaultClient
	}
	return &gateway.Gateway{BaseURL: g.Base, HTTP: c}
}

func (g *Gateway) Platform(ctx context.Context) (*gck.Platform, error) {
	p, err := g.client().Platform(ctx)
	if err != nil {
		return nil, err
	}
	out := (*gck.Platform)(p)
	return out, out.Check()
}

// AccountState is an account on one chain.
type AccountState struct {
	Address string `json:"address"`
	Shard   uint64 `json:"shard"`
	Balance uint64 `json:"balance,string"`
	Nonce   uint64 `json:"nonce,string"`
}

func (g *Gateway) Account(ctx context.Context, s uint64, a assetcap.Address) (AccountState, error) {
	state, err := g.client().Account(ctx, s, a)
	if err != nil {
		return AccountState{}, err
	}
	n, ok := state.Balance.Uint64()
	if !ok {
		return AccountState{}, errors.New("gochainkit: balance exceeds uint64")
	}
	return AccountState{Address: state.Address, Shard: s, Balance: n, Nonce: state.Nonce}, nil
}

func (g *Gateway) Submit(ctx context.Context, s gck.Signed) (Admission, error) {
	a, err := g.client().SubmitWithLookup(ctx, s.Submission())
	// WalletKit reports an already confirmed transaction as idempotent success.
	if errors.Is(err, gateway.ErrDuplicate) {
		err = nil
	}
	if err == nil && a.ID != s.ID {
		return a, fmt.Errorf("gochainkit: node admitted %s, signed %s", a.ID, s.ID)
	}
	return a, err
}

// TxStatus is a transaction's status on one shard.
type TxStatus = gateway.TxStatus

func (g *Gateway) Transaction(ctx context.Context, id string, s uint64) (TxStatus, error) {
	return g.client().Transaction(ctx, id, s)
}

func (g *Gateway) Receipt(ctx context.Context, id string, s uint64) (gck.Receipt, error) {
	raw, err := g.client().Receipt(ctx, id, s)
	if err != nil {
		return gck.Receipt{}, err
	}
	return g.decodeReceipt(ctx, raw)
}

func (g *Gateway) decodeReceipt(ctx context.Context, in gateway.RawReceipt) (gck.Receipt, error) {
	decoded, err := accountclient.DecodeReceipt(in)
	if err != nil {
		return gck.Receipt{}, err
	}
	out := gck.Receipt{ID: in.ID, Shard: in.Shard, BlockID: in.BlockID, Index: in.Index, Contract: &decoded.Receipt}
	if len(decoded.Messages) > 0 {
		p, err := g.Platform(ctx)
		if err != nil {
			return out, err
		}
		id, err := hex.DecodeString(p.Platform)
		if err != nil || len(id) != 32 {
			return out, errors.New("invalid platform")
		}
		ms, err := account.ReceiptMessages(in.Data, [32]byte(id))
		if err != nil {
			return out, err
		}
		if len(ms) == 0 {
			return out, errors.New("missing outbound message")
		}
		out.Outbound = &ms[0]
	}
	return out, nil
}

// Wait binds the receipt to the confirmed block and index before checking intent.
func (g *Gateway) Wait(ctx context.Context, s gck.Signed) (gck.Receipt, error) {
	verify, err := s.ReceiptVerifier()
	if err != nil {
		return gck.Receipt{}, err
	}
	raw, err := g.client().Wait(ctx, s.ID, s.Shard)
	if err != nil {
		return gck.Receipt{}, err
	}
	r, err := g.decodeReceipt(ctx, raw)
	if err != nil {
		return r, err
	}
	return verify(r)
}
