package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	query "github.com/lengzhao/GoChainKit/cap/query/account"
)

func TestGatewayRejectsForeignTransactionEvidence(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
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
