package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

func TestShardSelection(t *testing.T) {
	app := newExplorer("")
	for _, query := range []string{"shard=0", "shard=", "shard=01", "shard=-1", "shard=1&shard=2", "shard=18446744073709551616", "shard=%xx"} {
		for path, handler := range map[string]http.HandlerFunc{"/": app.serve, "/contracts": app.contracts} {
			w := httptest.NewRecorder()
			handler(w, httptest.NewRequest("GET", path+"?"+query, nil))
			if w.Code != 400 {
				t.Errorf("%s?%s: %d", path, query, w.Code)
			}
		}
	}
}

func TestExplorerShardIsolation(t *testing.T) {
	id := strings.Repeat("b", 64)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/shards" {
			fmt.Fprint(w, `{"shards":[{"id":1},{"id":2,"dynamicFee":true}]}`)
			return
		}
		for _, n := range []uint64{1, 2} {
			base := fmt.Sprintf("/v1/shards/%d/", n)
			if r.URL.Path == base+"system/"+nativeDirectory()[1].Address+"/GetTopN" || n == 1 && r.URL.Path == base+"system/"+nativeDirectory()[3].Address+"/GetParameters" {
				http.NotFound(w, r)
				return
			}
			if n == 2 && r.URL.Path == base+"fees" && r.URL.Query().Get("at") == id {
				w.Header().Set("X-Shard", "2")
				fmt.Fprintf(w, `{"shard":2,"at":"%s","height":"2","dynamic":true,"baseGasPrice":"111"}`, id)
				return
			}
			if r.URL.Path == base+"chain/finality/"+fmt.Sprint(n) {
				w.Header().Set("X-Shard", fmt.Sprint(n))
				fmt.Fprintf(w, `{"shard":%d,"height":"%d","block":"%s","checkpointHeight":"%d","checkpoint":"%s","final":true}`, n, n, id, n, id)
				return
			}
			if r.URL.Path == base+"blocks/"+id || r.URL.Path == base+"chain/head" {
				raw, err := wirecodec.Marshal(struct {
					Header       composed.ShardHeader
					Signature    []byte
					Transactions [][]byte
				}{Header: composed.ShardHeader{Height: n}})
				if err != nil {
					t.Error(err)
				}
				json.NewEncoder(w).Encode(wire{ID: id, Data: raw})
				return
			}
		}
		t.Error(r.URL)
		http.NotFound(w, r)
	}))
	defer api.Close()
	app := newExplorer(api.URL + "/v1/shards")
	for _, n := range []string{"2", "1", "2"} {
		r := httptest.NewRequest("GET", "/block/"+id+"?shard="+n, nil)
		r.Header.Set("Accept", "application/json")
		out := httptest.NewRecorder()
		app.serve(out, r)
		var doc struct {
			Version int
			Kind    string
			Data    page
		}
		if out.Code != 200 || out.Header().Get("Vary") != "Accept" || out.Header().Get("Content-Type") != "application/json" || json.Unmarshal(out.Body.Bytes(), &doc) != nil || doc.Version != 2 || doc.Kind != "page" || doc.Data.Shard != n || doc.Data.Block == nil || doc.Data.Block.ID != id || fmt.Sprint(doc.Data.Block.Height) != n || len(doc.Data.IDs) != 2 || (doc.Data.Pricing != nil) != (n == "2") {
			t.Fatalf("block JSON: %s", out.Body)
		}

		w := httptest.NewRecorder()
		app.serve(w, httptest.NewRequest("GET", "/block/"+id+"?shard="+n, nil))
		for _, want := range []string{"分片 " + n + " · 高度", "/block/" + id + "?shard=" + n, "#" + n + "</a>", `name="shard" value="` + n + `"`, "/contracts?shard=" + n, "切换到分片", "已终局（检查点 #" + n + "）"} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("missing %q (%d)", want, w.Code)
			}
		}
	}
	for _, n := range []string{"1", "2"} {
		r := httptest.NewRequest("GET", "/contracts?shard="+n, nil)
		r.Header.Set("Accept", "application/json")
		out := httptest.NewRecorder()
		app.contracts(out, r)
		var doc struct {
			Kind string
			Data contractPage
		}
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &doc) != nil || doc.Kind != "contracts" || !doc.Data.Index || doc.Data.Shard != n || doc.Data.Catalog == nil || fmt.Sprint(doc.Data.Catalog.Height) != n {
			t.Fatalf("catalog JSON: %s", out.Body)
		}

		w := httptest.NewRecorder()
		app.contracts(w, httptest.NewRequest("GET", "/contracts?shard="+n, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "#publish/example?shard="+n) || !strings.Contains(w.Body.String(), "高度 #"+n) {
			t.Fatalf("catalog %s: %d", n, w.Code)
		}
	}
}

func TestSummaryDoesNotRepeatTransactions(t *testing.T) {
	b := block{ID: "block", Txs: []tx{{ID: "first"}, {ID: "second"}}}
	for _, p := range []page{
		{Blocks: []*blockSummary{b.summary()}, Txs: b.Txs},
		{Block: b.summary(), Txs: b.Txs},
		{Block: b.summary(), Tx: &b.Txs[0]},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept", "application/json")
		respond(w, r, 200, "page", p)
		body := w.Body.String()
		if strings.Count(body, `"first"`) != 1 || !strings.Contains(body, `"TxCount":2`) || strings.Contains(body, `"Parent"`) || p.Tx != nil && strings.Contains(body, `"second"`) {
			t.Fatal(body)
		}
	}
}
