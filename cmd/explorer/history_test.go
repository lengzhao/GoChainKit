package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/indexer"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

func TestHistoryAPIAnchors(t *testing.T) {
	ctx := t.Context()
	x, e := indexer.New(indexer.Config{}, indexer.Deps{Backend: backend.NewMemory()})
	if e != nil {
		t.Fatal(e)
	}
	if e = x.Start(ctx); e != nil {
		t.Fatal(e)
	}
	defer x.Stop(ctx)
	env := composed.Envelope{Header: composed.Header{Type: composed.ShardBlockType, Version: composed.ShardHeaderVersion, Binding: make([]byte, 32),
		TransactionsRoot: composed.DoubleHash([]byte("gochainkit/composed/txs/v1\x00")), ReceiptsRoot: composed.DoubleHash([]byte("gochainkit/composed/receipts/v1\x00"))}}
	data, err := wirecodec.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString([]byte(env.ID()))
	mode := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode != "header" {
			w.Header().Set("X-Shard", "1")
		}
		a := id
		if mode == "fork" {
			a = "foreign"
		}
		if r.URL.Path == "/v1/shards/1/chain/head" {
			json.NewEncoder(w).Encode(wire{ID: id, Data: data})
			return
		}
		if r.URL.Path != "/v1/shards/1/chain/heights/0" || r.URL.Query().Get("at") != id || r.URL.Query().Get("receipts") != "1" {
			t.Error(r.URL)
		}
		v := map[string]any{"height": "0", "at": a, "id": id, "data": data}
		if mode == "receipt" {
			v["receipts"] = []wire{{ID: id}}
		}
		json.NewEncoder(w).Encode(v)
	}))
	defer srv.Close()
	app := newExplorer(srv.URL + "/v1/shards")
	app.history = x
	mux := http.NewServeMux()
	mux.HandleFunc("GET /index/{shard}/{kind}", app.indexQuery)
	check := func(path string, code int) {
		t.Helper()
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, httptest.NewRequest("GET", "/index/1/"+path, nil))
		if out.Code != code {
			t.Fatalf("%s: %d %s", path, out.Code, out.Body)
		}
	}
	check("status", 200)
	check("recent", 503)
	s, err := app.reader("1").snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"header", "fork", "receipt"} {
		mode = m
		if _, e = x.Advance(ctx, s.scope, s.head, s); e == nil {
			t.Fatal("accepted", m)
		}
	}
	mode = ""
	if _, e = x.Advance(ctx, s.scope, s.head, s); e != nil {
		t.Fatal(e)
	}
	check("height?value=0", 200)
	check("height?value=1", 404)
	check("recent?limit=101", 400)
	check(fmt.Sprintf("block?value=%s", id), 200)
	check("recent", 200)
}
