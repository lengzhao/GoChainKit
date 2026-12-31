package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/account"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type catalogFixture struct {
	reader
	load func(context.Context, string) (block, error)
}

func (f catalogFixture) read(ctx context.Context, id string) (block, error) { return f.load(ctx, id) }

func TestCatalog(t *testing.T) {
	id := func(i int) string { return fmt.Sprintf("%064x", i) }
	head := 14
	fork := false
	unavailable := true
	load := func(ctx context.Context, key string) (block, error) {
		h := head
		if key != "" {
			if _, err := fmt.Sscanf(key, "%x", &h); err != nil {
				return block{}, err
			}
		}
		if unavailable && h == 10 {
			return block{}, fmt.Errorf("missing")
		}
		if fork {
			return block{ID: id(200), Height: 1}, nil
		}
		k := "Go 源码"
		return block{ID: id(h), Height: uint64(h), Parent: id(h - 1), Txs: []tx{{ID: id(h), Kind: k, From: id(900)}, {ID: id(500), Kind: "合约包"}}}, nil
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1/contracts/"+id(114) {
			if r.URL.Query().Get("at") != id(14) {
				t.Error("anchor")
			}
			fmt.Fprintf(w, `{"at":"%s","contract":{"transaction":"%s","published":14,"address":"%s","status":"Active"}}`, id(14), id(14), id(114))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/1/contracts/") {
			http.NotFound(w, r)
			return
		}
		var n int
		if _, e := fmt.Sscanf(r.URL.Path, "/1/receipts/%x", &n); e != nil || n == 500 {
			t.Error(r.URL)
			return
		}
		status := "success"
		if n == 11 {
			status = "revert"
		}
		raw, e := wirecodec.Marshal(account.Receipt{Status: status, Contract: "contract_" + id(n+100)})
		if e != nil {
			t.Error(e)
		}
		json.NewEncoder(w).Encode(wire{ID: id(n), BlockID: id(n), Data: raw})
	}))
	defer api.Close()
	rd := newExplorer(api.URL).reader("1")
	fixture := catalogFixture{rd, load}
	var c catalog
	p, err := c.page(t.Context(), 1, fixture)
	if err != nil || !p.Partial || p.Total != 3 {
		t.Fatal(p, err)
	}
	unavailable = false
	p, err = c.page(t.Context(), 1, fixture)
	if err != nil || p.Partial || p.Total != 13 || p.Next != 2 || len(p.Rows) != 10 {
		t.Fatal(p, err)
	}
	p.statuses(t.Context(), rd)
	var html strings.Builder
	if err = view.ExecuteTemplate(&html, "contracts", contractPage{Shard: "1", Index: true, Catalog: &p}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"#publish/example", "#contract/1/" + id(114), "/contracts?page=2", "已激活"} {
		if !strings.Contains(html.String(), s) {
			t.Error(s)
		}
	}
	head++
	p, err = c.page(t.Context(), 2, fixture)
	if err != nil || p.Total != 14 || p.Prev != 1 || len(p.Rows) != 4 || p.Rows[3].Height != 1 {
		t.Fatal(p, err)
	}
	fork = true
	p, err = c.page(t.Context(), 1, fixture)
	if err != nil || p.Total != 0 || p.Partial {
		t.Fatal("stale fork", p, err)
	}
}
