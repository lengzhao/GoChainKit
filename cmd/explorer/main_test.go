package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
)

func TestInvalidQueries(t *testing.T) {
	app := newExplorer("")
	for _, path := range []string{"/search?q=-1", "/tx/117", "/address/no", "/search?q=bad"} {
		w := httptest.NewRecorder()
		app.serve(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 404 {
			t.Errorf("%s returned %d", path, w.Code)
		}
	}
}
func TestFinalityUnknown(t *testing.T) {
	var out strings.Builder
	if err := view.Execute(&out, page{Tx: &tx{Status: "success"}, Block: &blockSummary{Height: 117}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "最终性</dt><dd>未知") || !strings.Contains(out.String(), "#117") {
		t.Fatal(out.String())
	}
}

func TestMoney(t *testing.T) {
	if got := money(asset.Units(1)); got != "0.000000000000000001 GCK（1 最小单位）" {
		t.Fatal(got)
	}
}

func TestWalletAddressLink(t *testing.T) {
	address := strings.Repeat("de", 32)
	var out strings.Builder
	if err := view.Execute(&out, page{Address: address}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "http://localhost:18725/#send/"+address) || strings.Contains(out.String(), "parent.postMessage") {
		t.Fatal(out.String())
	}
}
