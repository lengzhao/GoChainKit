package gateway

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
)

func TestGatewayRejectsForeignTransactionEvidence(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Shard", "1")
		switch r.URL.Path {
		case "/v1/transactions/tx":
			w.Write([]byte(`{"id":"tx","blockId":"old","status":"confirmed","index":"0"}`))
		case "/v1/shards/1/receipts/tx":
			w.Write([]byte(`{"id":"tx","blockId":"new","index":"0"}`))
		default:
			w.Write([]byte(`{"id":"foreign","status":"accepted"}`))
		}
	}))
	defer srv.Close()
	g := Gateway{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := g.Submit(ctx, query.Signed{ID: "tx", Shard: 1}); err == nil {
		t.Fatal("accepted foreign admission")
	}
	if _, err := g.Transaction(ctx, "another", 1); err == nil {
		t.Fatal("accepted foreign transaction")
	}
	if _, err := g.Receipt(ctx, "another", 1); err == nil {
		t.Fatal("accepted foreign receipt")
	}
	if _, err := g.Wait(ctx, "tx", 1); err == nil {
		t.Fatal("accepted receipt from another block")
	}
}

func TestShardResponseIdentity(t *testing.T) {
	addr := asset.Address{0xab}
	owner := hex.EncodeToString(addr[:])
	for _, tc := range []struct {
		name, address        string
		headers              []string
		accountOK, receiptOK bool
	}{
		{"valid", strings.ToUpper(owner), []string{"1"}, true, true},
		{"other address", strings.Repeat("00", 32), []string{"1"}, false, true},
		{"missing address", "", []string{"1"}, false, true},
		{"foreign shard", owner, []string{"2"}, false, false},
		{"missing shard", owner, nil, false, false},
		{"duplicate shard", owner, []string{"1", "2"}, false, false},
		{"malformed shard", owner, []string{"one"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, v := range tc.headers {
					w.Header().Add("X-Shard", v)
				}
				if strings.Contains(r.URL.Path, "/accounts/") {
					fmt.Fprintf(w, `{"address":"%s","nonce":"9","balance":"123"}`, tc.address)
					return
				}
				w.Write([]byte(`{"id":"tx","blockId":"block","data":"AQ==","index":"0"}`))
			}))
			defer srv.Close()
			g := Gateway{BaseURL: srv.URL, HTTP: srv.Client()}
			a, err := g.Account(t.Context(), 1, addr)
			if (err == nil) != tc.accountOK || (err != nil && a.Nonce != 0) {
				t.Errorf("account: %+v %v", a, err)
			}
			b, err := g.Receipt(t.Context(), "tx", 1)
			if (err == nil) != tc.receiptOK || (err != nil && b.Data != nil) {
				t.Errorf("receipt: %+v %v", b, err)
			}
		})
	}
}
