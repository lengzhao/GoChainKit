package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	"github.com/lengzhao/GoChainKit/keystore"
	"github.com/lengzhao/GoChainKit/keystore/secret"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	gochainkit "github.com/lengzhao/GoChainKit/wallet/account"
	gckgw "github.com/lengzhao/GoChainKit/wallet/account/gateway"
	"github.com/lengzhao/WalletKit/passkey"
)

func testOnlineConfig(t *testing.T, base string) *onlineConfig {
	t.Helper()
	t.Setenv("WALLETKIT_TEST_PASSWORD", "only-for-local-tests")
	src, _ := secret.NewEnvironment(secret.Config{Environment: "WALLETKIT_TEST_PASSWORD"}, struct{}{})
	dir := t.TempDir() + "/keys"
	ks, err := keystore.NewEncryptedFile(keystore.FileConfig{Directory: dir}, src)
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(nil)
	if err := ks.Create(context.Background(), keycap.ID("test"), priv); err != nil {
		t.Fatal(err)
	}
	return &onlineConfig{Gateway: base, Keystore: dir, Key: "test", PasswordEnv: "WALLETKIT_TEST_PASSWORD"}
}

func TestOnlineWallet(t *testing.T) {
	p, _, err := newPlatform()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	nonces := []uint64{0, 7, 19}
	balances := []uint64{0, 1000, 2000}
	submits := 0
	down := false
	rejectSubmit := false
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			http.Error(w, "test node offline", http.StatusServiceUnavailable)
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/contracts/"):
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"code":"not_found"}}`)
		case r.URL.Path == "/v1/shards":
			shards := []map[string]any{}
			for _, s := range p.Shards {
				shards = append(shards, map[string]any{"id": s.ID, "network": s.Network, "chain": s.Chain, "reachable": true, "publication": account.PublicationProfile(30)})
			}
			reply(w, map[string]any{"platform": p.Platform, "shardCount": 2, "shards": shards})
		case r.URL.Path == "/v1/fees":
			s, _ := strconv.Atoi(r.URL.Query().Get("shard"))
			reply(w, map[string]any{"from": 0, "fees": p.Shards[s-1].Fees})
		case strings.Contains(r.URL.Path, "/accounts/"):
			var s uint64
			fmt.Sscanf(r.URL.Path, "/v1/shards/%d/accounts/", &s)
			w.Header().Set("X-Shard", strconv.FormatUint(s, 10))
			parts := strings.Split(r.URL.Path, "/")
			reply(w, gckgw.AccountState{Address: parts[len(parts)-1], Balance: balances[s], Nonce: nonces[s]})
		case r.Method == "POST" && r.URL.Path == "/v1/transactions":
			if rejectSubmit {
				http.Error(w, "submission response unavailable", http.StatusServiceUnavailable)
				return
			}
			var in struct{ Data string }
			json.NewDecoder(r.Body).Decode(&in)
			tx, err := (gochainkit.Signed{Data: in.Data}).Decode()
			if err != nil {
				t.Error(err)
				return
			}

			if tx.Nonce != nonces[*tx.Shard]+1 {
				t.Errorf("nonce %d", tx.Nonce)
			}
			nonces[*tx.Shard]++
			balances[*tx.Shard] -= tx.Amount + tx.Fee
			submits++
			chain, _ := p.Chain(*tx.Shard)
			v, err := tx.Transaction()
			if err != nil {
				t.Error(err)
				return
			}
			wrapped, e := account.Wrap(v, chain)
			if e != nil {
				t.Error(e)
			}
			reply(w, gckgw.Admission{ID: fmt.Sprintf("%x", []byte(wrapped.ID())), Status: "pending"})
		case rejectSubmit && strings.HasPrefix(r.URL.Path, "/v1/transactions/"):
			// An ambiguous submission must also lack evidence on read-back.
			reply(w, gckgw.TxStatus{ID: strings.TrimPrefix(r.URL.Path, "/v1/transactions/"), Status: "unknown"})
		default:
			reply(w, gckgw.TxStatus{ID: strings.TrimPrefix(r.URL.Path, "/v1/transactions/"), Status: "pending"})
		}
	}))
	defer backend.Close()
	h, err := newConfiguredServer(context.Background(), "localhost", "http://localhost:8080", testOnlineConfig(t, backend.URL))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	call := func(method, path string, body []byte, want int, out any) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Fatalf("%s %s = %d: %s", method, path, res.StatusCode, b)
		}
		if out != nil {
			if err := json.Unmarshal(b, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, s := range []uint64{2, 1, 2} {
		var out gckgw.AccountState
		call("GET", fmt.Sprintf("/api/account?shard=%d", s), nil, 200, &out)
		if out.Shard != s || out.Balance != balances[s] || out.Nonce != nonces[s] {
			t.Fatalf("wrong shard state: %+v", out)
		}
	}
	call("GET", "/api/account", nil, 400, nil)
	call("GET", "/api/account?shard=3", nil, 400, nil)
	phone := virtualauthn.New("localhost", "http://localhost:8080")
	var reg struct {
		Ceremony string
		Options  protocol.CredentialCreation
	}
	call("POST", "/api/register/begin", []byte(`{"spc":true}`), 200, &reg)
	call("POST", "/api/register/finish?spc=1&ceremony="+url.QueryEscape(reg.Ceremony), phone.Create(&reg.Options), 200, nil)
	for attempt := 0; attempt < 3; attempt++ {
		s := 1 + attempt%2
		if attempt == 2 {
			mu.Lock()
			rejectSubmit = true
			mu.Unlock()
		}
		var b struct {
			Ceremony string
			SPC      passkey.PaymentRequest
			TX       map[string]any
		}
		req := fmt.Sprintf(`{"purpose":"tx","mode":"spc","to":"%s","amount":10,"shard":%d,"dst":%d}`, bob, s, s)
		call("POST", "/api/authorize/begin", []byte(req), 200, &b)
		if b.TX["nonce"] != strconv.FormatUint(nonces[s]+1, 10) || b.TX["shard"] != float64(s) {
			t.Fatalf("wrong preparation %+v", b.TX)
		}
		if submits != min(attempt, 2) {
			t.Fatal("prepare submitted transaction")
		}
		ch, _ := base64.RawURLEncoding.DecodeString(b.SPC.Challenge)
		assertion := phone.Assert("payment.get", ch, []byte("demo-user"), map[string]any{"payment": map[string]any{"rpId": b.SPC.RPID, "topOrigin": "http://localhost:8080", "payeeName": b.SPC.PayeeName, "total": b.SPC.Total, "instrument": b.SPC.Instrument}})
		var result struct {
			TxID              string
			Shard             uint64
			Submitted         bool
			SubmissionUnknown bool
		}
		path := "/api/authorize/finish?ceremony=" + url.QueryEscape(b.Ceremony)
		call("POST", path, assertion, 200, &result)
		if result.Submitted != (attempt < 2) || result.SubmissionUnknown != (attempt == 2) || result.Shard != uint64(s) || result.TxID == "" {
			t.Fatalf("bad submission %+v", result)
		}
		var recovered struct {
			TxID      string
			Shard     uint64
			Submitted bool
		}
		call("GET", "/api/operation?ceremony="+url.QueryEscape(b.Ceremony), nil, 200, &recovered)
		if recovered.TxID != result.TxID || recovered.Shard != result.Shard || recovered.Submitted != result.Submitted {
			t.Fatalf("cannot recover result %+v", recovered)
		}
		call("POST", path, assertion, 403, nil)
		call("GET", fmt.Sprintf("/api/transaction?id=%s&shard=%d", result.TxID, s), nil, 200, nil)
	}
	mu.Lock()
	rejectSubmit = false
	balances[1] = 100000000
	mu.Unlock()
	var pub struct {
		Ceremony, Summary string
		Options           protocol.CredentialAssertion
	}
	source := []byte(`{"purpose":"publish","mode":"webauthn","shard":1,"source":"package contract\n//vm:view\nfunc Read() uint64{return 1}\n"}`)
	for attempt := 0; attempt < 2; attempt++ {
		call("POST", "/api/authorize/begin", source, 200, &pub)
		if !strings.Contains(pub.Summary, "Source SHA256") {
			t.Fatal(pub.Summary)
		}
		var res struct {
			TxID      string
			Submitted bool
		}
		path := "/api/authorize/finish?ceremony=" + url.QueryEscape(pub.Ceremony)
		assertion := phone.Get(&pub.Options, []byte("demo-user"))
		if attempt == 1 {
			call("POST", path, assertion, 400, nil)
			break
		}
		call("POST", path, assertion, 200, &res)
		if len(res.TxID) != 64 || !res.Submitted {
			t.Fatal(res)
		}
		t.Log("Publish", res.TxID)
		call("POST", path, assertion, 403, nil)
	}
	mu.Lock()
	if submits != 3 {
		t.Fatalf("submits %d", submits)
	}
	down = true
	mu.Unlock()
	call("GET", "/api/account?shard=1", nil, 502, nil)
	call("POST", "/api/authorize/begin", []byte(fmt.Sprintf(`{"purpose":"tx","mode":"spc","to":"%s","amount":10,"shard":1,"dst":1}`, bob)), 502, nil)
}

func TestOnlineRequiresSPCAndExplicitShard(t *testing.T) {
	// Configuration is rejected before a public gateway can be contacted.
	for _, base := range []string{"http://example.com", "https://127.0.0.1", "http://127.0.0.1/path"} {
		cfg := onlineConfig{Gateway: base, Keystore: "unused", Key: "test", PasswordEnv: "TEST"}
		if _, _, _, err := cfg.connect(context.Background()); err == nil {
			t.Fatalf("accepted %s", base)
		}
	}
	// Use the same handlers with a non-nil gateway; invalid requests must be
	// rejected before a network lookup, not interpreted as shard zero.
	p, _, _ := newPlatform()
	s := &server{p: p, gateway: &gckgw.Gateway{Base: "http://127.0.0.1:1"}}
	for _, body := range []string{
		fmt.Sprintf(`{"purpose":"tx","mode":"spc","to":"%s","amount":1}`, bob),
		fmt.Sprintf(`{"purpose":"tx","mode":"webauthn","to":"%s","amount":1,"shard":2}`, bob),
	} {
		req := httptest.NewRequest("POST", "/api/authorize/begin", strings.NewReader(body))
		w := httptest.NewRecorder()
		s.authorizeBegin(w, req)
		if w.Code != 400 {
			t.Fatalf("invalid online tx status %d: %s", w.Code, w.Body.String())
		}
	}
}
