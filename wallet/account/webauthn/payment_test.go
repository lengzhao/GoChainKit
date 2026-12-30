package webauthn_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	native "github.com/lengzhao/GoChainKit/wallet/account/webauthn"
)

func TestPrepareTransfer(t *testing.T) {
	a := virtualauthn.New("localhost", "http://localhost:18725")
	pub, err := a.Key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, balance, nonce, want string }{
		{"exact balance", "124", "2", ""},
		{"missing fee", "123", "2", "insufficient balance including fee"},
		{"nonce exhausted", "124", "18446744073709551615", "nonce exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/shards":
					fmt.Fprint(w, `{"shardCount":1,"shards":[{"id":1,"network":"root","chain":"01","reachable":true}]}`)
				case "/v1/fees":
					fmt.Fprint(w, `{"fees":{"gasPrice":"1"}}`)
				default:
					w.Header().Set("X-Shard", "1")
					fmt.Fprintf(w, `{"address":%q,"nonce":%q,"balance":%q}`, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], tc.nonce, tc.balance)
				}
			}))
			defer srv.Close()
			gw := &gateway.Gateway{BaseURL: srv.URL, HTTP: srv.Client()}
			p, err := native.PrepareTransfer(t.Context(), gw, 1, pub, strings.Repeat("02", 32), "0.000000000000000123")
			if tc.want != "" {
				if err == nil || err.Error() != tc.want {
					t.Fatalf("got %v, want %s", err, tc.want)
				}
				return
			}
			if err != nil || p.Nonce != 3 || p.Chain != "01" || p.Payment.Value != "0.000000000000000123" {
				t.Fatal(p, err)
			}
		})
	}
}
