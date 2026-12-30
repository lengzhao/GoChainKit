package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	gochainkit "github.com/lengzhao/GoChainKit/wallet/account"
	gckgw "github.com/lengzhao/GoChainKit/wallet/account/gateway"
	"github.com/lengzhao/WalletKit/passkey"
)

// TestOnlineLiveWallet uses the exact HTTP API used by the page, real nodes
// and a software SPC authenticator. It does not assert native UI legibility.
func TestOnlineLiveWallet(t *testing.T) {
	path := os.Getenv("WALLETKIT_LOCALHOST_CONFIG")
	if path == "" {
		t.Skip("run scripts/localhost-wallet-e2e.sh")
	}
	cfg, err := readOnlineConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	h, err := newConfiguredServer(ctx, "localhost", "http://localhost:8080", cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	call := func(method, path string, body []byte, out any) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, data)
		}
		if out != nil {
			if e := json.Unmarshal(data, out); e != nil {
				t.Fatal(e)
			}
		}
	}
	evidence := func(step string, data any) {
		b, _ := json.Marshal(map[string]any{"step": step, "data": data})
		t.Logf("EVIDENCE %s", b)
	}
	var state struct {
		Account string
		Mode    string
		Chain   string
		Shards  []gochainkit.Shard
	}
	call("GET", "/api/state", nil, &state)
	if state.Mode != "online" || len(state.Shards) < 2 {
		t.Fatalf("bad online platform %+v", state)
	}
	evidence("platform", state)
	gw := &gckgw.Gateway{Base: cfg.Gateway}
	nodeData, err := os.ReadFile(os.Getenv("WALLETKIT_LOCALHOST_NETWORK"))
	if err != nil {
		t.Fatal(err)
	}
	var network struct {
		Shards []struct {
			ID    uint64
			Nodes []struct{ API string }
		}
	}
	if err := json.Unmarshal(nodeData, &network); err != nil {
		t.Fatal(err)
	}
	query := func(s uint64) gckgw.AccountState {
		t.Helper()
		var st gckgw.AccountState
		call("GET", fmt.Sprintf("/api/account?shard=%d", s), nil, &st)
		nodeURL := network.Shards[s-1].Nodes[0].API + "/v1/accounts/" + state.Account
		req, _ := http.NewRequestWithContext(ctx, "GET", nodeURL, nil)
		response, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		var expected gckgw.AccountState
		if response.StatusCode != 200 {
			response.Body.Close()
			t.Fatalf("direct node status %d", response.StatusCode)
		}
		e = json.NewDecoder(response.Body).Decode(&expected)
		response.Body.Close()
		if e != nil {
			t.Fatal(e)
		}
		expected.Shard = s
		if st != expected {
			t.Fatalf("wallet/node mismatch %+v != %+v", st, expected)
		}
		return st
	}
	for _, s := range []uint64{2, 1, 2} {
		evidence(fmt.Sprintf("switch/query shard %d matches node", s), query(s))
	}
	phone := virtualauthn.New("localhost", "http://localhost:8080")
	var reg struct {
		Ceremony string
		Options  protocol.CredentialCreation
	}
	call("POST", "/api/register/begin", []byte(`{"spc":true}`), &reg)
	call("POST", "/api/register/finish?spc=1&ceremony="+url.QueryEscape(reg.Ceremony), phone.Create(&reg.Options), nil)
	for s := uint64(1); s <= 2; s++ {
		before := [3]gckgw.AccountState{{}, query(1), query(2)}
		req := []byte(fmt.Sprintf(`{"purpose":"tx","mode":"spc","to":"%s","amount":10,"shard":%d,"dst":%d}`, bob, s, s))
		var b struct {
			Ceremony string
			SPC      passkey.PaymentRequest
			TX       struct {
				Shard uint64
				Nonce string
				Fee   string
			}
		}
		// An abandoned ceremony (native cancellation sends no assertion) has no
		// transaction at either node and consumes no nonce.
		call("POST", "/api/authorize/begin", req, &b)
		if query(s) != before[s] {
			t.Fatal("prepare changed node state")
		}
		evidence(fmt.Sprintf("cancel/no finish shard %d no state change", s), query(s))
		call("POST", "/api/authorize/begin", req, &b)
		if b.TX.Shard != s || b.TX.Nonce != fmt.Sprint(before[s].Nonce+1) {
			t.Fatalf("wrong target %+v", b.TX)
		}
		evidence(fmt.Sprintf("SPC preparation shard %d", s), b.TX)
		ch, _ := base64.RawURLEncoding.DecodeString(b.SPC.Challenge)
		assertion := phone.Assert("payment.get", ch, []byte("demo-user"), map[string]any{"payment": map[string]any{"rpId": b.SPC.RPID, "topOrigin": "http://localhost:8080", "payeeName": b.SPC.PayeeName, "total": b.SPC.Total, "instrument": b.SPC.Instrument}})
		var result struct {
			TxID              string
			Shard             uint64
			Submitted         bool
			SubmissionUnknown bool
		}
		call("POST", "/api/authorize/finish?ceremony="+url.QueryEscape(b.Ceremony), assertion, &result)
		if !result.Submitted || result.Shard != s || result.SubmissionUnknown {
			t.Fatalf("submission %+v", result)
		}
		evidence(fmt.Sprintf("SPC verified/submitted shard %d", s), result)
		for {
			st, e := gw.Transaction(ctx, result.TxID, s)
			if e == nil && st.Status == "confirmed" {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("confirmation timeout: %v", e)
			case <-time.After(300 * time.Millisecond):
			}
		}
		var status map[string]any
		call("GET", fmt.Sprintf("/api/transaction?id=%s&shard=%d", result.TxID, s), nil, &status)
		if status["receipt"] == nil {
			t.Fatal("confirmed without receipt")
		}
		evidence(fmt.Sprintf("wallet status/receipt shard %d", s), status)
		after := [3]gckgw.AccountState{{}, query(1), query(2)}
		if after[s].Nonce != before[s].Nonce+1 || after[3-s] != before[3-s] || after[s].Balance >= before[s].Balance {
			t.Fatalf("shard isolation before=%+v after=%+v", before, after)
		}
		evidence(fmt.Sprintf("post-submit node comparison shard %d", s), after)
	}
}
