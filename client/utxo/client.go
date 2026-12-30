// Package utxoclient queries coins and submits previously signed transactions.
package utxoclient

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	utxoapi "github.com/lengzhao/GoChainKit/cap/query/utxo"
	"github.com/lengzhao/GoChainKit/client/httpapi"
)

type Client struct{ *httpapi.Client }

func NewClient(base string) (*Client, error) {
	c, err := httpapi.New(base)
	if err != nil {
		return nil, err
	}
	return &Client{c}, nil
}

func (c *Client) Balance(ctx context.Context, address assetcap.Address) (utxoapi.UTXOBalance, error) {
	owner := hex.EncodeToString(address[:])
	out := utxoapi.UTXOBalance{}
	offset := 0
	for pages := 0; pages < 4096; pages++ {
		path := "/v1/addresses/" + owner + "/utxos?limit=256&offset=" + strconv.Itoa(offset)
		if out.At != "" {
			path += "&at=" + url.QueryEscape(out.At)
		}
		var page utxoapi.UTXOBalance
		if err := c.Request(ctx, "GET", path, nil, &page); err != nil {
			return out, err
		}
		if page.Address != owner || page.At == "" || (out.At != "" && (out.At != page.At || out.Height != page.Height || out.Spendable != page.Spendable || out.Immature != page.Immature)) {
			return out, fmt.Errorf("inconsistent balance response")
		}
		if offset == 0 {
			out = page
		} else {
			out.Coins = append(out.Coins, page.Coins...)
		}
		if page.NextOffset == 0 {
			out.NextOffset = 0
			return out, nil
		}
		if page.NextOffset != offset+len(page.Coins) || page.NextOffset <= offset {
			return out, fmt.Errorf("invalid pagination cursor")
		}
		offset = page.NextOffset
	}
	return out, fmt.Errorf("wallet output listing limit exceeded")
}

type Admission struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	BlockID string `json:"blockId"`
}

func (c *Client) Network(ctx context.Context) (string, error) {
	var node struct {
		Protocol struct {
			Network string `json:"network"`
		} `json:"protocol"`
	}
	if err := c.Request(ctx, "GET", "/v1/node", nil, &node); err != nil {
		return "", err
	}
	if node.Protocol.Network == "" {
		return "", fmt.Errorf("missing node network")
	}
	return node.Protocol.Network, nil
}
func (c *Client) Submit(ctx context.Context, id string, data []byte) (Admission, error) {
	var out Admission
	err := c.Request(ctx, "POST", "/v1/transactions", map[string][]byte{"data": data}, &out)
	if err == nil && out.ID != id {
		return Admission{}, fmt.Errorf("admission transaction ID mismatch")
	}
	return out, err
}

// SubmitWithLookup never rebroadcasts after an ambiguous response.
func (c *Client) SubmitWithLookup(ctx context.Context, id string, data []byte) (Admission, error) {
	a, err := c.Submit(ctx, id, data)
	if !httpapi.Ambiguous(err) {
		return a, err
	}
	status, block, e := c.Reconcile(ctx, id, base64.StdEncoding.EncodeToString(data), 0, err)
	if e != nil {
		return Admission{}, e
	}
	return Admission{ID: id, Status: status, BlockID: block}, nil
}
