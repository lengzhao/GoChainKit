package height

import (
	"context"
	"encoding/json"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
	"net/http"
	"net/http/httptest"
	"testing"
)

type index struct {
	*testprotocol.Format
	owner *core.LedgerIdentity
}

func (i index) LedgerID() *core.LedgerIdentity { return i.owner }
func (i index) AtHeight(_ context.Context, id core.ID, h uint64) (core.Block, error) {
	if id != "anchor" || h != 0 {
		return nil, core.ErrNotFound
	}
	return testprotocol.Frame{}, nil
}
func TestHeightHTTPRequiresAnchor(t *testing.T) {
	p := testprotocol.New("height")
	r, e := New(Config{}, Deps{Protocol: p, Index: index{p, core.NewLedgerIdentity()}})
	if e != nil {
		t.Fatal(e)
	}
	mux := http.NewServeMux()
	for _, route := range r.Routes() {
		mux.Handle(route.Pattern, route.Handler)
	}
	for _, tc := range []struct {
		url  string
		code int
	}{{"/v1/chain/heights/0?at=616e63686f72", 200}, {"/v1/chain/heights/0", 400}, {"/v1/chain/heights/x?at=616e63686f72", 400}, {"/v1/chain/heights/1?at=616e63686f72", 404}} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", tc.url, nil))
		if w.Code != tc.code {
			t.Fatalf("%s: %d %s", tc.url, w.Code, w.Body)
		}
		if tc.code == 200 {
			var v map[string]any
			if e = json.Unmarshal(w.Body.Bytes(), &v); e != nil || v["height"] != "0" {
				t.Fatal(v, e)
			}
		}
	}
}

type receiptIndex struct{ index }

func (receiptIndex) ReceiptBlock(context.Context, core.ID) (core.ID, []core.Receipt, error) {
	return "", []core.Receipt{{TransactionID: "one", Data: []byte{1}}, {TransactionID: "two", Data: []byte{2}}}, nil
}

func TestAnchoredReceiptOrderAndBinding(t *testing.T) {
	p := testprotocol.New("height")
	idx := index{p, core.NewLedgerIdentity()}
	other := receiptIndex{index{p, core.NewLedgerIdentity()}}
	if _, err := New(Config{}, Deps{Protocol: p, Index: idx, Receipts: other}); err != core.ErrLedgerMismatch {
		t.Fatal(err)
	}
	srv, err := New(Config{}, Deps{Protocol: p, Index: idx, Receipts: receiptIndex{idx}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, route := range srv.Routes() {
		mux.Handle(route.Pattern, route.Handler)
	}
	for _, param := range []string{"", "&receipts=1"} {
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, httptest.NewRequest("GET", "/v1/chain/heights/0?at=616e63686f72"+param, nil))
		var v struct {
			Receipts []struct {
				ID   string
				Data []byte
			}
		}
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &v) != nil {
			t.Fatal(out.Body.String())
		}
		if param == "" && v.Receipts != nil || param != "" && (len(v.Receipts) != 2 || v.Receipts[0].ID != "6f6e65" || v.Receipts[1].ID != "74776f") {
			t.Fatal(v)
		}
	}
}
