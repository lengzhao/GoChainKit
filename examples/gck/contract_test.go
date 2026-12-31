package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	abi "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	native "github.com/lengzhao/GoChainKit/wallet/account/webauthn"
	"github.com/lengzhao/WalletKit/passkey"
)

func TestContractGate(t *testing.T) {
	t.Setenv("GCK_DEV_SPC", "2/CALL,1/PUBLISH")
	if enabled(1, "CALL") || enabled(2, "DEPLOY") || !enabled(2, "CALL") || enabled(0, "CALL") {
		t.Fatal("operation leaked across shards")
	}
}
func TestContractPreview(t *testing.T) {
	a := virtualauthn.New("localhost", origin)
	pub, _ := a.Key.PublicKey.Bytes()
	platform := query.Platform{ShardCount: 1, Shards: []query.PlatformShard{{ID: 1, Network: "root", Chain: strings.Repeat("ab", 32)}}}
	src := []byte("package contract")
	publish, err := account.PublishCall(src, [32]byte{1}, [32]byte{2}, 100000)
	if err != nil {
		t.Fatal(err)
	}
	publication, _ := account.DecodePublish(publish.Args)
	addr := publication.Address()
	hash := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
	args, err := abi.EncodeArgs(^uint64(0))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := abi.DecodeArgs(args)
	f := abi.Function{Name: "Write", Inputs: []abi.Parameter{{Schema: raw.Args[0].Type}}}
	data, _ := json.Marshal(map[string]any{"version": 3, "functions": []abi.Function{f}})
	snap := &wallet.Contract{At: "ab", Shard: 1, ABI: data, Source: src, Meta: query.Source{Address: fmt.Sprintf("%x", addr), ABIHash: hash(data), SourceHash: hash(src), Compiler: fmt.Sprintf("%x", publication.Compiler), Runtime: fmt.Sprintf("%x", publication.Runtime), Status: "Active"}}
	for _, test := range []struct {
		op, field string
		call      account.Call
		c         *wallet.Contract
	}{
		{"CALL", "18446744073709551615", account.Call{Contract: addr, Method: "Write", Args: args, GasLimit: 100000}, snap},
		{"PUBLISH", string(src), publish, nil}, {"DEPLOY", "010203", account.DeployCall([]byte{1, 2, 3}, 100000), nil},
	} {
		t.Run(test.op, func(t *testing.T) {
			tx := account.Transaction{PublicKey: pub, Nonce: 7, Shard: account.ShardID(1), Call: test.call}
			if test.c != nil {
				tx.Allowance = asset.Units(42)
			}
			pay, review, e := quoteSnapshot(native.Preparation{Platform: &platform, Tx: tx, Balance: asset.Units(1000000)}, test.c, nil)
			if e != nil {
				t.Fatal(e)
			}
			for _, field := range []string{test.field, platform.Shards[0].Chain, fmt.Sprintf("%x", tx.Sender()), fmt.Sprintf("%x", tx.Contract), hash(tx.Args), pay.PayeeName, "Nonce 7", "GasLimit 100000", "Max debit " + pay.Value + " GCK", "MaxFee " + pay.Fee.Coins(), "Allowance " + tx.Allowance.Coins(), "NFT"} {
				if !strings.Contains(review, field) {
					t.Fatalf("missing %s: %s", field, review)
				}
			}
			original := bytes.Clone(tx.Args)
			tx.Args[0] ^= 1
			if test.c != nil {
				if _, _, err := quoteSnapshot(native.Preparation{Platform: &platform, Tx: tx, Balance: asset.Units(1000000)}, test.c, nil); err == nil {
					t.Fatal("accepted corrupted args")
				}
			}
			proof := spcAssert(t, a, native.PaymentRequest(pay, a.ID), nil, nil)
			signed, e := native.Finish(pay, a.ID, proof)
			if e != nil {
				t.Fatal(e)
			}
			final, e := wallet.DecodeSigned(signed)
			if e != nil || !bytes.Equal(final.Args, original) || final.VerifySPC(platform.ChainID(1)) != nil {
				t.Fatal("frozen transaction mismatch", e)
			}
		})
	}
}

func TestContractSubmitOnce(t *testing.T) {
	t.Setenv("GCK_DEV_SPC", "2/DEPLOY")
	a := virtualauthn.New("localhost", origin)
	pub, _ := a.Key.PublicKey.Bytes()
	addr, _ := wallet.SPCAddress(pub)
	var count atomic.Int32
	var expected, data atomic.Value
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/shards":
			fmt.Fprintf(w, `{"shardCount":2,"shards":[{"id":1,"network":"root"},{"id":2,"network":"child","reachable":true,"chain":"%s"}]}`, strings.Repeat("ac", 32))
		case "/v1/fees":
			fmt.Fprint(w, "{}")
		case fmt.Sprintf("/v1/shards/2/accounts/%x", addr):
			w.Header().Set("X-Shard", "2")
			fmt.Fprintf(w, `{"address":"%x","balance":"1000000000000000000","nonce":"3"}`, addr)
		case "/v1/transactions":
			count.Add(1)
			var body struct{ Data string }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Data == "" || body.Data != data.Load() || r.ContentLength > 5<<20 {
				t.Error("unsigned request")
			}
			fmt.Fprintf(w, `{"id":"%s","status":"pending"}`, expected.Load())
		default:
			t.Error(r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer h.Close()
	s := newServer()
	s.gw.BaseURL = h.URL
	prepare := func() object {
		out, e := s.contract(t.Context(), metadata{ID: a.ID}, pub, contractInput{Shard: 2, Op: "DEPLOY", Gas: 100000, Code: "010203"})
		if e != nil {
			t.Fatal(e)
		}
		return out.(object)
	}
	b := prepare()
	q := request{ID: b["id"].(string)}
	if _, e := s.call(t.Context(), "cancel", q); e != nil {
		t.Fatal(e)
	}
	if _, e := s.call(t.Context(), "submit", q); e == nil || count.Load() != 0 {
		t.Fatal("cancelled request submitted")
	}
	b = prepare()
	q.ID = b["id"].(string)
	q.Credential = spcAssert(t, a, b["payment"].(*passkey.PaymentRequest), nil, nil)
	signed, e := native.Finish(s.requests[q.ID].payment, s.requests[q.ID].meta.ID, q.Credential)
	if e != nil {
		t.Fatal(e)
	}
	expected.Store(signed.ID)
	data.Store(signed.Data)
	if _, e = s.call(t.Context(), "submit", q); e != nil {
		t.Fatal(e)
	}
	if _, e = s.call(t.Context(), "submit", q); e == nil || count.Load() != 1 {
		t.Fatal("duplicate submission")
	}
	reg, err := s.call(t.Context(), "register", request{})
	if err != nil {
		t.Fatal(err)
	}
	options := reg.(object)
	user, err := s.call(t.Context(), "registered", request{ID: options["id"].(string), Credential: a.Create(options["options"].(*protocol.CredentialCreation))})
	if err != nil {
		t.Fatal(err)
	}
	token := user.(object)["token"].(string)
	for _, size := range []int{1315351, account.MaxCodeBytes, account.MaxCodeBytes + 1} {
		code := bytes.Repeat([]byte{0xab}, size)
		if path := os.Getenv("GCK_DEPLOY_FIXTURE"); size == 1315351 && path != "" {
			code, err = os.ReadFile(path)
			if err != nil || len(code) != size {
				t.Fatalf("fixture: %v, size %d", err, len(code))
			}
		}
		input := contractInput{Shard: 2, Op: "DEPLOY", Gas: 10000000, Code: hex.EncodeToString(code)}
		raw, err := json.Marshal(request{Token: token, Contract: &input})
		if err != nil {
			t.Fatal(err)
		}
		w := postGCK(s, "/prepare", raw)
		t.Logf("deploy=%d hex=%d prepare=%d HTTP %d", size, len(input.Code), len(raw), w.Code)
		if size > account.MaxCodeBytes {
			if w.Code != 400 || !strings.Contains(w.Body.String(), "exceeds") || count.Load() != 3 {
				t.Fatal("expected explicit code limit")
			}
			continue
		}
		var preview struct {
			ID, Review string
			Payment    *passkey.PaymentRequest
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &preview) != nil || preview.Payment == nil || !strings.HasSuffix(preview.Review, "Code "+input.Code) {
			t.Fatalf("preview failed %.160s", w.Body.String())
		}
		q = request{ID: preview.ID, Credential: spcAssert(t, a, preview.Payment, nil, nil)}
		signed, err := native.Finish(s.requests[q.ID].payment, s.requests[q.ID].meta.ID, q.Credential)
		if err != nil {
			t.Fatal(err)
		}
		expected.Store(signed.ID)
		data.Store(signed.Data)
		raw, err = json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		before := count.Load()
		w = postGCK(s, "/submit", raw)
		t.Logf("submit=%d signed base64=%d HTTP %d", len(raw), len(signed.Data), w.Code)
		if w.Code != 200 || count.Load() != before+1 {
			t.Fatal(w.Body.String())
		}
	}
}

func postGCK(s *server, path string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", origin+path, bytes.NewReader(body))
	r.Header.Set("Origin", origin)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestBodyLimits(t *testing.T) {
	for _, tc := range []struct {
		path, body string
		limit      int
	}{
		{"/prepare", `{"contract":{}}`, prepareBodyBytes},
		{"/prepare", "{}", defaultBodyBytes},
		{"/submit", "{}", defaultBodyBytes},
		{"/balance", "{}", defaultBodyBytes},
	} {
		raw := append([]byte(tc.body), bytes.Repeat([]byte(" "), tc.limit-len(tc.body))...)
		for n, status := range []int{400, 413} {
			w := postGCK(newServer(), tc.path, raw)
			if w.Code != status || (n == 1 && !strings.Contains(w.Body.String(), "exceeds")) {
				t.Fatalf("%s size=%d: %d %s", tc.path, len(raw), w.Code, w.Body.String())
			}
			raw = append(raw, ' ')
		}
	}
}

func TestNativePublishPreparation(t *testing.T) {
	t.Setenv("GCK_DEV_SPC", "1/PUBLISH")
	a := virtualauthn.New("localhost", origin)
	pub, _ := a.Key.PublicKey.Bytes()
	profile := account.PublicationProfile(30)
	foreign := *profile
	foreign.ByteGas++
	for _, tc := range []struct {
		name    string
		profile *query.PublicationProfile
		gas     uint64
		balance string
	}{
		{"valid", profile, 100000, "1000000"},
		{"disabled", nil, 100000, "1000000"},
		{"foreign gas", &foreign, 100000, "1000000"},
		{"below minimum", profile, 1, "1000000"},
		{"insufficient funds", profile, 100000, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/shards":
					json.NewEncoder(w).Encode(object{"shardCount": 1, "shards": []object{{"id": 1, "network": "root", "chain": "01", "reachable": true, "publication": tc.profile}}})
				case "/v1/fees":
					fmt.Fprint(w, `{"fees":{"gasPrice":"1"}}`)
				default:
					w.Header().Set("X-Shard", "1")
					fmt.Fprintf(w, `{"address":%q,"nonce":"3","balance":%q}`, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], tc.balance)
				}
			}))
			defer h.Close()
			s := newServer()
			s.gw.BaseURL = h.URL
			input := contractInput{Shard: 1, Op: "PUBLISH", Gas: tc.gas, Source: "package contract"}
			if tc.name == "valid" {
				result, e := s.estimatePublish(t.Context(), pub, input)
				if e != nil || result.(object)["fee"] == "0" || len(s.requests) != 0 {
					t.Fatal(result, e)
				}
				input.Gas = result.(object)["gas"].(uint64)
			}
			out, err := s.contract(t.Context(), metadata{ID: a.ID}, pub, input)
			if tc.name != "valid" {
				if err == nil || len(s.requests) != 0 {
					t.Fatalf("invalid publish staged: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			pay := s.requests[out.(object)["id"].(string)].payment
			tx := pay.Transaction()
			p, err := account.DecodePublish(tx.Args)
			if err != nil || p.Compiler != profile.Compiler || p.Runtime != profile.Runtime || tx.Nonce != 4 || pay.Value != pay.Fee.Coins() {
				t.Fatalf("unexpected publish: %v nonce=%d value=%s fee=%s", err, tx.Nonce, pay.Value, pay.Fee.Coins())
			}
		})
	}
}
