package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRecoveryOnlyRequiresPayingShard(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.RequestURI() {
		case "/v1/shards":
			io.WriteString(w, `{"shardCount":2,"shards":[{"id":1,"network":"one","reachable":true,"chain":"aa"},{"id":2,"network":"two","reachable":false}]}`)
		case "/v1/fees?shard=1":
			io.WriteString(w, `{"from":1,"fees":{"crossTransfer":"7"}}`)
		default:
			t.Errorf("unexpected lookup %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	g := Gateway{BaseURL: s.URL, HTTP: s.Client()}
	p, err := g.SigningPlatform(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Shard(2); !ok || p.ChainID(1) == "" || p.ChainID(2) != "" || p.Validate() == nil {
		t.Fatalf("invalid signing view: %+v", p)
	}
	for _, id := range []uint64{0, 2, 3} {
		if _, err := g.SigningPlatform(t.Context(), id); err == nil {
			t.Fatalf("accepted unavailable payer %d", id)
		}
	}
}
