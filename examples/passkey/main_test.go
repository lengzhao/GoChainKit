package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	"github.com/lengzhao/WalletKit/passkey"
)

// TestDrillOverHTTP replays the real-device drill with a software
// authenticator against the same HTTP API the browser page uses.
func TestDrillOverHTTP(t *testing.T) {
	const origin = "http://localhost:8080"
	h, err := newServer("localhost", origin)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	call := func(path string, body []byte, want int, out any) {
		t.Helper()
		res, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		t.Logf("POST %s -> %d %s", path, res.StatusCode, bytes.TrimSpace(b))
		if res.StatusCode != want {
			t.Fatalf("POST %s: status %d, want %d", path, res.StatusCode, want)
		}
		if out != nil {
			if err := json.Unmarshal(b, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	register := func(dev *virtualauthn.Authenticator, want int) {
		t.Helper()
		var b struct {
			Ceremony string
			Options  protocol.CredentialCreation
		}
		call("/api/register/begin", []byte("{}"), 200, &b)
		call("/api/register/finish?ceremony="+url.QueryEscape(b.Ceremony), dev.Create(&b.Options), want, nil)
	}
	authorize := func(dev *virtualauthn.Authenticator, req string, tamper string, want int) (string, []byte) {
		t.Helper()
		var b struct {
			Ceremony string
			Options  protocol.CredentialAssertion
		}
		call("/api/authorize/begin", []byte(req), 200, &b)
		resp := dev.Get(&b.Options, []byte("demo-user"))
		path := "/api/authorize/finish?ceremony=" + url.QueryEscape(b.Ceremony) + "&tamper=" + tamper
		call(path, resp, want, nil)
		return path, resp
	}
	tx := `{"purpose":"tx","to":"` + bob + `","amount":10,"shard":2,"dst":1}`

	phone := virtualauthn.New("localhost", origin)
	register(phone, 200)
	path, resp := authorize(phone, tx, "0", 200)
	call(path, resp, 403, nil)     // replay
	authorize(phone, tx, "1", 403) // tamper

	evil := virtualauthn.New("localhost", "https://evil.test")
	evil.ID, evil.Key = phone.ID, phone.Key
	evil.Count = phone.Count
	authorize(evil, tx, "0", 403) // wrong origin

	backup := virtualauthn.New("localhost", origin)
	var b struct{ Ceremony string }
	call("/api/register/begin", []byte("{}"), 403, &b) // backup without approval
	authorize(phone, `{"purpose":"add-passkey"}`, "0", 200)
	register(backup, 200)

	// Revoking needs a passkey approval for that credential.
	authorize(backup, `{"purpose":"revoke","credential":"`+b64(phone.ID)+`"}`, "0", 200)
	authorize(phone, tx, "0", 403)  // revoked
	authorize(backup, tx, "0", 200) // recovery path
}

// Cross-site and rebinding requests are refused before reaching the handlers.
func TestSameOrigin(t *testing.T) {
	const origin = "http://localhost:8080"
	h, err := newServer("localhost", origin)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		host, origin, ctype string
		want                int
	}{
		"text/plain CSRF":  {"localhost:8080", "", "text/plain", http.StatusUnsupportedMediaType},
		"foreign origin":   {"localhost:8080", "https://evil.test", "application/json", http.StatusForbidden},
		"rebinding host":   {"evil.test", origin, "application/json", http.StatusMisdirectedRequest},
		"same origin json": {"localhost:8080", origin, "application/json", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/register/begin", strings.NewReader("{}"))
		req.Host = tc.host
		req.Header.Set("Content-Type", tc.ctype)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", name, rec.Code, tc.want)
		}
	}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

var bob = strings.Repeat("b0", 32)

// TestSPCDrillOverHTTP replays the SPC part of the drill: the browser shows
// the payment request natively and returns a "payment.get" assertion.
func TestSPCDrillOverHTTP(t *testing.T) {
	const origin = "http://localhost:8080"
	h, err := newServer("localhost", origin)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	call := func(path string, body []byte, want int, out any) {
		t.Helper()
		res, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		t.Logf("POST %s -> %d %s", path, res.StatusCode, bytes.TrimSpace(b))
		if res.StatusCode != want {
			t.Fatalf("POST %s: status %d, want %d", path, res.StatusCode, want)
		}
		if out != nil {
			if err := json.Unmarshal(b, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	phone := virtualauthn.New("localhost", origin)
	var reg struct {
		Ceremony string
		Options  protocol.CredentialCreation
	}
	call("/api/register/begin", []byte(`{"spc":true}`), 200, &reg)
	if reg.Options.Response.Extensions.Extra["payment"] == nil {
		t.Fatal("SPC registration without payment extension")
	}
	call("/api/register/finish?spc=1&ceremony="+url.QueryEscape(reg.Ceremony), phone.Create(&reg.Options), 200, nil)

	type begin struct {
		Ceremony string
		SPC      passkey.PaymentRequest
		Options  protocol.CredentialAssertion
		TX       struct {
			To     string
			Amount string // decimal string: JSON numbers lose digits in the page
			Fee    string
			Native map[string]string
		}
	}
	tx := `{"purpose":"tx","mode":"spc","to":"` + bob + `","amount":9007199254740993,"shard":1,"dst":2}`
	start := func() begin {
		var b begin
		call("/api/authorize/begin", []byte(tx), 200, &b)
		return b
	}
	shown := func(b begin, edit func(map[string]any)) []byte {
		ch, _ := base64.RawURLEncoding.DecodeString(b.SPC.Challenge)
		p := map[string]any{"rpId": b.SPC.RPID, "topOrigin": origin, "payeeName": b.SPC.PayeeName,
			"total":      map[string]any{"currency": b.SPC.Total.Currency, "value": b.SPC.Total.Value},
			"instrument": map[string]any{"displayName": b.SPC.Instrument.DisplayName, "icon": b.SPC.Instrument.Icon}}
		if edit != nil {
			edit(p)
		}
		return phone.Assert("payment.get", ch, []byte("demo-user"), map[string]any{"payment": p})
	}
	finish := func(b begin, tamper string) string {
		return "/api/authorize/finish?ceremony=" + url.QueryEscape(b.Ceremony) + "&tamper=" + tamper
	}

	b := start()
	if b.SPC.PayeeName != bob || b.SPC.Total.Value != "9007199254740993" || b.SPC.Total.Currency != "GCK" ||
		b.SPC.Instrument.DisplayName != "GoChainKit shard 1 → shard 2 · fee 5 GCK · nonce 1" || b.SPC.Instrument.Icon != origin+"/spc-icon.png" {
		t.Fatalf("SPC request: %+v", b.SPC)
	}
	if b.TX.To != bob || b.TX.Native["payeeName"] != bob || b.TX.Amount != "9007199254740993" || b.TX.Fee != "5" {
		t.Fatalf("page view: %+v", b.TX)
	}
	var ok struct {
		SPC              bool
		NodeAccepted     bool
		TxID             string
		Canonical        map[string]string
		SignedClientData map[string]string
	}
	resp := shown(b, nil)
	call(finish(b, "0"), resp, 200, &ok)
	if !ok.SPC || !ok.NodeAccepted || ok.TxID == "" {
		t.Fatalf("signed: %+v", ok)
	}
	if c, s := ok.Canonical, ok.SignedClientData; c["to"] != bob || c["amount"] != "9007199254740993" || c["unit"] != "GCK" ||
		s["payeeName"] != bob || s["amount"] != "9007199254740993" || s["unit"] != "GCK" || s["instrument"] != b.SPC.Instrument.DisplayName {
		t.Fatalf("canonical %v / signed back %v", c, s)
	}
	call(finish(b, "0"), resp, 403, nil) // replay

	b = start() // the page changed the displayed amount
	call(finish(b, "0"), shown(b, func(m map[string]any) { m["total"] = map[string]any{"currency": "GCK", "value": "1"} }), 403, nil)
	b = start() // the server changes the amount after approval
	call(finish(b, "amount"), shown(b, nil), 403, nil)
	b = start() // the server changes the recipient after approval
	call(finish(b, "payee"), shown(b, nil), 403, nil)
	b = start() // an ordinary assertion cannot stand in for SPC
	ch, _ := base64.RawURLEncoding.DecodeString(b.SPC.Challenge)
	call(finish(b, "0"), phone.Assert("webauthn.get", ch, []byte("demo-user"), nil), 403, nil)

	var st struct {
		Credentials []struct{ SPC, PaymentGet bool }
	}
	res, err := http.Get(srv.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(res.Body).Decode(&st)
	res.Body.Close()
	if len(st.Credentials) != 1 || !st.Credentials[0].SPC || !st.Credentials[0].PaymentGet {
		t.Fatalf("state: %+v", st)
	}
	res, err = http.Get(srv.URL + "/spc-icon.png")
	if err != nil || res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("icon: %v %v", err, res)
	}
}

// TestSPCAmountsAndPayeeTail checks the precision boundary amounts and the
// recipient tail in the instrument line over HTTP: the page view, the SPC
// request and the signed-back client data carry the exact digits, and the
// payee line keeps the full address.
func TestSPCAmountsAndPayeeTail(t *testing.T) {
	const origin = "http://localhost:8080"
	const distinct = "3f9c2a7e5b1d48c06e2f917a4bd3c5e80a6f1b2c9d7e43a5f0816c2e9b4d7a51"
	h, err := newServer("localhost", origin)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	post := func(path, body string, out any) int {
		t.Helper()
		res, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if out != nil {
			json.NewDecoder(res.Body).Decode(out)
		}
		return res.StatusCode
	}
	phone := virtualauthn.New("localhost", origin)
	var reg struct {
		Ceremony string
		Options  protocol.CredentialCreation
	}
	post("/api/register/begin", `{"spc":true}`, &reg)
	if code := post("/api/register/finish?spc=1&ceremony="+url.QueryEscape(reg.Ceremony), string(phone.Create(&reg.Options)), nil); code != 200 {
		t.Fatalf("register: %d", code)
	}
	for _, c := range []struct {
		amount, instrument string
		tail               int
	}{
		{"9007199254740991", "to …9b4d7a51 · GoChainKit shard 2 → shard 1 · fee 3 GCK · nonce 1", 8},
		{"9007199254740992", "to …0816c2e9b4d7a51 · GoChainKit shard 2 → shard 1 · fee 3 GCK · nonce 2", 15},
		{"9007199254740993", "GoChainKit shard 2 → shard 1 · fee 3 GCK · nonce 3", 0},
		{"18446744073709551612", "to …9b4d7a51 · GoChainKit shard 2 → shard 1 · fee 3 GCK · nonce 4", 8},
	} {
		var b struct {
			Ceremony string
			SPC      passkey.PaymentRequest
			TX       struct {
				To, Amount string
				Native     map[string]string
			}
		}
		body := fmt.Sprintf(`{"purpose":"tx","mode":"spc","to":"%s","amount":%s,"shard":2,"dst":1,"payeeTail":%d}`, distinct, c.amount, c.tail)
		if code := post("/api/authorize/begin", body, &b); code != 200 {
			t.Fatalf("begin %s: %d", c.amount, code)
		}
		if b.TX.Amount != c.amount || b.TX.To != distinct || b.SPC.PayeeName != distinct || b.SPC.Total.Value != c.amount ||
			b.SPC.Instrument.DisplayName != c.instrument || b.TX.Native["instrument"] != c.instrument {
			t.Fatalf("amount %s tail %d: view %+v request %+v", c.amount, c.tail, b.TX, b.SPC)
		}
		ch, _ := base64.RawURLEncoding.DecodeString(b.SPC.Challenge)
		p := map[string]any{"rpId": b.SPC.RPID, "topOrigin": origin, "payeeName": b.SPC.PayeeName,
			"total":      map[string]any{"currency": b.SPC.Total.Currency, "value": b.SPC.Total.Value},
			"instrument": map[string]any{"displayName": b.SPC.Instrument.DisplayName, "icon": b.SPC.Instrument.Icon}}
		var ok struct {
			SPC, NodeAccepted bool
			Canonical         map[string]string
			SignedClientData  map[string]string
		}
		code := post("/api/authorize/finish?ceremony="+url.QueryEscape(b.Ceremony), string(phone.Assert("payment.get", ch, []byte("demo-user"), map[string]any{"payment": p})), &ok)
		if code != 200 || !ok.SPC || !ok.NodeAccepted || ok.Canonical["amount"] != c.amount || ok.SignedClientData["amount"] != c.amount ||
			ok.SignedClientData["payeeName"] != distinct || ok.SignedClientData["instrument"] != c.instrument {
			t.Fatalf("finish %s: %d %+v", c.amount, code, ok)
		}
	}
	// The tail length is bounded; an address of 64 hex characters has no
	// 65-character tail.
	if code := post("/api/authorize/begin", `{"purpose":"tx","mode":"spc","to":"`+distinct+`","amount":1,"shard":2,"dst":1,"payeeTail":65}`, nil); code != 400 {
		t.Fatalf("payee tail 65: %d", code)
	}
}
