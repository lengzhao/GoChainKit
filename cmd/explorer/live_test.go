package main

import (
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
	old := gateway
	defer func() { gateway = old }()
	base := os.Getenv("GCK_TEST_GATEWAY")
	if base == "" {
		base = "http://127.0.0.1:31900"
	}
	gateway = base + "/v1/shards"
	shard := os.Getenv("GCK_TEST_SHARD")
	if shard == "" {
		shard = "1"
	}
	for _, path := range []string{"/tx/" + id + "?shard=" + shard, "/search?q=" + id + "&shard=" + shard} {
		w := httptest.NewRecorder()
		serve(w, httptest.NewRequest("GET", path, nil))
		for _, want := range []string{"交易详情", "分片 " + shard + " · 高度", "执行状态</dt><dd>success", `接收方</dt><dd><a href="/address/`, "?shard=" + shard} {
			if w.Code != 200 || !strings.Contains(w.Body.String(), want) || strings.Contains(w.Body.String(), "手续费</dt><dd>未知") {
				t.Fatalf("%s: %d missing %q", path, w.Code, want)
			}
		}
	}
}
