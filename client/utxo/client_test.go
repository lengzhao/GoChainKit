package utxoclient

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	utxoapi "github.com/lengzhao/GoChainKit/cap/query/utxo"
)

func TestClientAnchorsPaginationAndRejectsWrongOwner(t *testing.T) {
	owner := assetcap.Address{1}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 2 && r.URL.Query().Get("at") != "abcd" {
			t.Error("unanchored second page")
		}
		b := utxoapi.UTXOBalance{At: "abcd", Address: hex.EncodeToString(owner[:]), Height: 3, Coins: []utxoapi.UTXOWireCoin{{Amount: 1}}}
		if calls == 1 {
			b.NextOffset = 1
		}
		json.NewEncoder(w).Encode(b)
	}))
	defer server.Close()
	client, err := NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, err := client.Balance(context.Background(), owner)
	if err != nil || len(b.Coins) != 2 {
		t.Fatal(b, err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(utxoapi.UTXOBalance{Address: "wrong"})
	}))
	defer bad.Close()
	client, _ = NewClient(bad.URL)
	if _, err = client.Balance(context.Background(), owner); err == nil {
		t.Fatal("wrong owner response accepted")
	}
}

func TestSubmitChecksIDAndWireBytes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Data string `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Method != "POST" || r.URL.Path != "/v1/transactions" || req.Data != "AQID" {
			t.Error("bad submission", req, err)
		}
		json.NewEncoder(w).Encode(Admission{ID: "actual"})
	}))
	defer server.Close()
	client, err := NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Submit(t.Context(), "wrong", []byte{1, 2, 3}); err == nil {
		t.Fatal("accepted wrong transaction")
	}
	if _, err := client.Submit(t.Context(), "actual", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
}

func TestSubmitWithLookup(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.RequestURI())
		if r.Method == "POST" {
			w.WriteHeader(502)
			return
		}
		w.Write([]byte(`{"id":"abc","status":"pending","data":"AQ=="}`))
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	a, err := c.SubmitWithLookup(t.Context(), "abc", []byte{1})
	if err != nil || a.Status != "pending" || len(calls) != 2 || calls[0] != "POST /v1/transactions" || calls[1] != "GET /v1/transactions/abc" {
		t.Fatal(a, err, calls)
	}
	if _, err = c.SubmitWithLookup(t.Context(), "abc", []byte{2}); err == nil {
		t.Fatal("accepted different transaction bytes")
	}
}
