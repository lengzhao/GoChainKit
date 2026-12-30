package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestGatewayReadOnly(t *testing.T) {
	id := os.Getenv("GCK_TEST_TX")
	if id == "" {
		t.Skip("set GCK_TEST_TX to a local successful transfer")
	}
	base := os.Getenv("GCK_TEST_GATEWAY")
	if base == "" {
		base = "http://127.0.0.1:31900"
	}
	app := newExplorer(base + "/v1/shards")
	shard := os.Getenv("GCK_TEST_SHARD")
	if shard == "" {
		shard = "1"
	}
	for _, path := range []string{"/tx/" + id + "?shard=" + shard, "/search?q=" + id + "&shard=" + shard} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Accept", "application/json")
		data := httptest.NewRecorder()
		app.serve(data, req)
		var result struct {
			Version int
			Kind    string
			Data    page
		}
		if data.Code != 200 || json.Unmarshal(data.Body.Bytes(), &result) != nil || result.Version != 2 || result.Kind != "page" || result.Data.Shard != shard {
			t.Fatalf("unexpected JSON for %s: %d", path, data.Code)
		}
		tx := result.Data.Tx
		if tx == nil || tx.ID != id || tx.Status != "success" || tx.To == "" || tx.Fee == "未知" {
			t.Fatalf("incomplete transfer %s: %+v", path, tx)
		}
		w := httptest.NewRecorder()
		app.serve(w, httptest.NewRequest("GET", path, nil))
		for _, want := range []string{"交易详情", "分片 " + shard + " · 高度", "执行状态</dt><dd>success", `接收方</dt><dd><a href="/address/`, "?shard=" + shard} {
			if w.Code != 200 || !strings.Contains(w.Body.String(), want) || strings.Contains(w.Body.String(), "手续费</dt><dd>未知") {
				t.Fatalf("%s: %d missing %q", path, w.Code, want)
			}
		}
	}
}
