package main

import (
	"encoding/json"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	"github.com/lengzhao/WalletKit/passkey"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
)

// Only the test binary supplies a virtual platform authenticator.
func TestWeb(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node 22 required")
	}
	s := newServer()
	if url := os.Getenv("GCK_TEST_GATEWAY"); url != "" {
		s.gw.BaseURL = url
	}
	a := virtualauthn.New("localhost", origin)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/balance":
			if os.Getenv("GCK_WEB") != "1" {
				w.Write([]byte(`{"shard":1,"balance":"0","nonce":"0"}`))
				return
			}
			r.Host = "localhost:18725"
			s.ServeHTTP(w, r)
		case "/virtual-create":
			var opts protocol.CredentialCreation
			if e := json.NewDecoder(r.Body).Decode(&opts); e != nil {
				http.Error(w, e.Error(), 400)
				return
			}
			w.Write(a.Create(&opts))
		case "/virtual-assert":
			var p passkey.PaymentRequest
			if e := json.NewDecoder(r.Body).Decode(&p); e != nil {
				http.Error(w, e.Error(), 400)
				return
			}
			w.Write(spcAssert(t, a, &p, nil, nil))
		default:
			r.Host = "localhost:18725"
			s.ServeHTTP(w, r)
		}
	}))
	defer h.Close()
	cmd := exec.CommandContext(t.Context(), "node", "web.test.mjs", h.URL)
	out, e := cmd.CombinedOutput()
	t.Log(string(out))
	if e != nil {
		t.Fatal(e)
	}
}
