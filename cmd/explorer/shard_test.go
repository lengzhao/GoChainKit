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
	for _, query := range []string{"shard=0", "shard=", "shard=01", "shard=-1", "shard=1&shard=2", "shard=18446744073709551616", "shard=%xx"} {
		for path, handler := range map[string]http.HandlerFunc{"/": serve, "/contracts": contracts} {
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
			fmt.Fprint(w, `{"shards":[{"id":1},{"id":2}]}`)
			return
		}
		for _, n := range []uint64{1, 2} {
			base := fmt.Sprintf("/v1/shards/%d/", n)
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
	old := gateway
	defer func() { gateway = old }()
	gateway = api.URL + "/v1/shards"
	for _, n := range []string{"2", "1", "2"} {
		w := httptest.NewRecorder()
		serve(w, httptest.NewRequest("GET", "/block/"+id+"?shard="+n, nil))
		for _, want := range []string{"分片 " + n + " · 高度", "/block/" + id + "?shard=" + n, "#" + n + "</a>", `name="shard" value="` + n + `"`, "/contracts?shard=" + n, "切换到分片"} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("missing %q (%d)", want, w.Code)
			}
		}
	}
	for _, n := range []string{"1", "2"} {
		w := httptest.NewRecorder()
		contracts(w, httptest.NewRequest("GET", "/contracts?shard="+n, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "#publish/example?shard="+n) || !strings.Contains(w.Body.String(), "高度 #"+n) {
			t.Fatalf("catalog %s: %d", n, w.Code)
		}
	}
}
