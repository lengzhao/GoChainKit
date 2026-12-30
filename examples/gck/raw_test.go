package main

import (
	"bytes"
	"compress/flate"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	native "github.com/lengzhao/GoChainKit/wallet/account/webauthn"
	"github.com/lengzhao/WalletKit/passkey"
)

func compressTest(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, _ := flate.NewWriter(&out, flate.BestSpeed)
	if _, e := w.Write(b); e != nil {
		t.Fatal(e)
	}
	if e := w.Close(); e != nil {
		t.Fatal(e)
	}
	return out.Bytes()
}
func TestRawBounds(t *testing.T) {
	for _, b := range [][]byte{nil, {1, 2}, make([]byte, account.MaxCodeBytes+1), compressTest(t, make([]byte, account.MaxPackageBytes+1))} {
		if _, e := checkedPackage(t.Context(), b, [32]byte{}); e == nil {
			t.Fatal("accepted invalid package")
		}
	}
}

func TestRawRelay(t *testing.T) {
	path := os.Getenv("GCK_DEPLOY_FIXTURE")
	if path == "" {
		t.Skip("set GCK_DEPLOY_FIXTURE to joint6/code")
	}
	code, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	const target = "d1a364e8e3176e40d3869be1329eab159488417ccab9637a81381dc1b24245ba"
	const peer = "contract_72cff283751cc31f4a116995a7a598f687386a64e7877abe88f8fcc18a8105a8"
	addr, _ := wallet.ParseAddress(target)
	artifactMeta, e := checkedPackage(t.Context(), code, addr)
	if e != nil {
		t.Fatal(e)
	}
	z := flate.NewReader(bytes.NewReader(code))
	pkg, _ := io.ReadAll(z)
	z.Close()
	_, wasm, _ := artifact.Split(pkg)
	artifactMeta.ABI.Version++
	bad, _ := artifact.Encode(artifactMeta, wasm)
	pkg[len(pkg)-1] ^= 1
	for _, b := range [][]byte{append(bytes.Clone(code), 0), compressTest(t, bad), compressTest(t, pkg)} {
		if _, e := checkedPackage(t.Context(), b, addr); e == nil {
			t.Fatal("accepted package mutation")
		}
	}
	t.Setenv("GCK_DEV_SPC", "1/CALL,1/DEPLOY")
	a := virtualauthn.New("localhost", origin)
	pub, _ := a.Key.PublicKey.Bytes()
	sender, _ := wallet.SPCAddress(pub)
	var mode, id atomic.Value
	mode.Store("")
	id.Store("")
	var count atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Shard", "1")
		m := mode.Load().(string)
		block := strings.Repeat("bb", 32)
		switch r.URL.Path {
		case "/v1/shards":
			chain := strings.Repeat("ac", 32)
			if m == "chain" {
				chain = strings.Repeat("ad", 32)
			}
			fmt.Fprintf(w, `{"shardCount":1,"shards":[{"id":1,"network":"root","reachable":true,"chain":"%s"}]}`, chain)
		case "/v1/fees":
			fmt.Fprint(w, "{}")
		case fmt.Sprintf("/v1/shards/1/accounts/%x", sender):
			fmt.Fprintf(w, `{"address":"%x","balance":"1000000000000000000","nonce":"%d"}`, sender, count.Load())
		case "/v1/transactions":
			count.Add(1)
			fmt.Fprintf(w, `{"id":"%s","status":"pending"}`, id.Load())
		case "/v1/transactions/" + id.Load().(string):
			status := "confirmed"
			if m == "pending" {
				status = m
			}
			json.NewEncoder(w).Encode(gateway.TxStatus{ID: id.Load().(string), Status: status, BlockID: block})
		case "/v1/shards/1/receipts/" + id.Load().(string):
			status := account.StatusSuccess
			if m == "failed" {
				status = account.StatusRevert
			}
			data, _ := wirecodec.Marshal(account.Receipt{Status: status, Contract: "contract_" + target})
			rec := gateway.RawReceipt{ID: id.Load().(string), Shard: 1, BlockID: block, Data: data}
			switch m {
			case "wrongID":
				rec.ID = block
			case "shard":
				rec.Shard = 2
			case "index":
				rec.Index++
			case "block":
				rec.BlockID = "other"
			case "missing":
				http.NotFound(w, r)
				return
			}
			json.NewEncoder(w).Encode(rec)
		default:
			http.NotFound(w, r)
		}
	}))
	defer h.Close()
	s := newServer()
	s.gw.BaseURL = h.URL
	prepare := func(q contractInput) object {
		b, e := s.contract(t.Context(), metadata{ID: a.ID}, pub, q)
		if e != nil {
			t.Fatal(e)
		}
		return b.(object)
	}
	submit := func(b object) string {
		req := request{ID: b["id"].(string), Credential: spcAssert(t, a, b["payment"].(*passkey.PaymentRequest), nil, nil)}
		signed, e := native.Finish(s.requests[req.ID].payment, s.requests[req.ID].meta.ID, req.Credential)
		if e != nil {
			t.Fatal(e)
		}
		tx, e := wallet.DecodeSigned(signed)
		if e != nil {
			t.Fatal(e)
		}
		if !tx.IsDeploy() && (tx.Contract != addr || tx.Method != "Relay" || tx.Nonce != 2) {
			t.Fatal("wrong call")
		}
		id.Store(signed.ID)
		if _, e = s.call(t.Context(), "submit", req); e != nil {
			t.Fatal(e)
		}
		if _, e = s.call(t.Context(), "submit", req); e == nil {
			t.Fatal("replayed")
		}
		return signed.ID
	}
	dep := submit(prepare(contractInput{Shard: 1, Op: "DEPLOY", Code: hex.EncodeToString(code), Gas: 15000000}))
	info, err := s.inspect(t.Context(), "inspect", pub, &contractInput{Shard: 1, Target: target, RawDeployID: dep})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range info.(object)["methods"].([]methodInfo) {
		if f.Name == "Relay" && !f.View {
			found = true
		}
	}
	if !found {
		t.Fatal("missing Relay method")
	}
	q := contractInput{Shard: 1, Op: "CALL", RawDeployID: dep, Target: target, Method: "Relay", Gas: 3000000, Params: []json.RawMessage{json.RawMessage(`"` + peer + `"`)}}
	for _, m := range []string{"chain", "pending", "failed", "wrongID", "shard", "index", "block", "missing", "unknown", "target", "params", "method", "source"} {
		t.Run(m, func(t *testing.T) {
			mode.Store(m)
			in := q
			switch m {
			case "unknown":
				in.RawDeployID = "unknown"
			case "target":
				in.Target = strings.Repeat("aa", 32)
			case "params":
				in.Params = nil
			case "method":
				in.Method = "NoSuch"
			case "source":
				in.RawDeployID = ""
			}
			if _, e := s.contract(t.Context(), metadata{}, pub, in); e == nil {
				t.Fatal("accepted")
			}
		})
	}
	mode.Store("")
	p, e := s.gw.SigningPlatform(t.Context(), 1)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.rawCall(t.Context(), p, []byte("another wallet"), q, addr); e == nil {
		t.Fatal("foreign wallet")
	}
	snap, e := s.rawCall(t.Context(), p, pub, q, addr)
	if e != nil {
		t.Fatal(e)
	}
	tx := account.Transaction{Shard: account.ShardID(1), PublicKey: pub, Nonce: 2, Call: snap.call}
	tx.Args = bytes.Clone(tx.Args)
	tx.Args[len(tx.Args)-1] ^= 1
	if _, _, e = quoteSnapshot(native.Preparation{Platform: p, Tx: tx, Balance: asset.Units(100000000)}, nil, snap); e == nil {
		t.Fatal("changed args")
	}
	tx.Call = snap.call
	snap.function.View = true
	if _, _, e = quoteSnapshot(native.Preparation{Platform: p, Tx: tx, Balance: asset.Units(100000000)}, nil, snap); e == nil {
		t.Fatal("view")
	}
	b := prepare(q)
	for _, str := range []string{dep, target, peer, "221ff29bc52076a8ff790b3e614ba359cffe3037313bf5d2dfbdd445041528fa", "204d016a5f43ebee943fbd640104976fb13bf6f5865c16a1153aee391867c9a9", "ABI SHA256", "Anchor", "Max debit", "Nonce 2"} {
		if !strings.Contains(b["review"].(string), str) {
			t.Fatal(str)
		}
	}
	req := request{ID: b["id"].(string)}
	if _, e = s.call(t.Context(), "cancel", req); e != nil {
		t.Fatal(e)
	}
	if _, e = s.call(t.Context(), "submit", req); e == nil || count.Load() != 1 {
		t.Fatal("cancel submitted")
	}
	submit(prepare(q))
	if count.Load() != 2 {
		t.Fatal(count.Load())
	}
}
