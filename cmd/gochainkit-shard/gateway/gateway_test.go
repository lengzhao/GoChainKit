package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	gatewayclient "github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/shard"
)

// fakeShard answers like a node of shard id and counts requests per path.
type fakeShard struct {
	id   uint64
	mf   *shard.Manifest
	hits atomic.Int64
	last atomic.Value
}

func (f *fakeShard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.hits.Add(1)
	f.last.Store(r.Method + " " + r.URL.RequestURI())
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v1/node":
		json.NewEncoder(w).Encode(map[string]any{"protocol": map[string]string{"name": "composed", "version": "1/" + strings.Repeat("0", 63) + string(rune('0'+f.id)), "network": f.mf.Network(f.id)}})
	case r.URL.Path == "/v1/chain/head":
		json.NewEncoder(w).Encode(map[string]any{"id": "aa", "data": "big", "shard": f.id})
	case strings.HasPrefix(r.URL.Path, "/v1/transactions/"):
		if f.id == 2 {
			json.NewEncoder(w).Encode(map[string]any{"id": "found", "shard": f.id})
			return
		}
		w.WriteHeader(404)
		w.Write([]byte(`{"error":{"code":"not_found"}}`))
	default:
		json.NewEncoder(w).Encode(map[string]any{"shard": f.id, "path": r.URL.RequestURI()})
	}
}

func gatewayFixture(t *testing.T) (*shard.Manifest, []*fakeShard, *httptest.Server, *httptest.Server) {
	t.Helper()
	mf := &shard.Manifest{Version: shard.Version, Name: "gw", GenesisTime: 1700000000}
	for s := range uint64(2) {
		mf.Shards = append(mf.Shards, shard.Shard{ID: s + 1, Members: []shard.Member{{ID: "s" + strconv.Itoa(int(s+1)), Key: shard.Key{Algorithm: shard.KeyAlgorithm, Bytes: bytes.Repeat([]byte{byte(s + 1)}, 32)}}},
			Fees: shard.Fees{GasPrice: assetcap.Units(1 + uint64(s))}})
	}
	mf.Normalize()
	fakes := []*fakeShard{{id: 1, mf: mf}, {id: 2, mf: mf}}
	s0 := httptest.NewServer(fakes[0])
	s1 := httptest.NewServer(fakes[1])
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close() // a stopped member: transport errors
	g, e := NewGateway(mf, [][]string{{dead.URL, s0.URL}, {s1.URL}}, http.DefaultClient)
	if e != nil {
		t.Fatal(e)
	}
	gw := httptest.NewServer(g.Handler())
	t.Cleanup(func() { gw.Close(); s0.Close(); s1.Close() })
	return mf, fakes, gw, s1
}

func call(t *testing.T, method, url string, body []byte) (int, map[string]any, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out, resp.Header
}

func TestGatewayRoutesByShard(t *testing.T) {
	mf, fakes, gw, s1 := gatewayFixture(t)
	// One address, two independent accounts: each query names its chain.
	a := assetcap.Address{7: 1}
	addr := hex.EncodeToString(a[:])
	for s := range uint64(2) {
		status, out, h := call(t, "GET", gw.URL+"/v1/accounts/"+addr+"?shard="+strconv.Itoa(int(s+1))+"&at=ab", nil)
		if status != 200 || out["shard"] != float64(s+1) || h.Get("X-Shard") != strconv.Itoa(int(s+1)) || out["path"] != "/v1/accounts/"+addr+"?at=ab" {
			t.Fatal("account routing", s, status, out)
		}
	}
	before := [2]int64{fakes[0].hits.Load(), fakes[1].hits.Load()}
	for q, want := range map[string]int{"": 400, "?at=ab": 400, "?shard=": 400, "?shard=01": 400, "?shard=x": 400, "?shard=0": 404, "?shard=3": 404} {
		status, out, _ := call(t, "GET", gw.URL+"/v1/accounts/"+addr+q, nil)
		if status != want {
			t.Fatal("account query", q, status, out)
		}
	}
	if fakes[0].hits.Load() != before[0] || fakes[1].hits.Load() != before[1] {
		t.Fatal("a query without a valid shard reached a node")
	}
	// Fees per chain, from the manifest.
	for s := range uint64(2) {
		status, out, h := call(t, "GET", gw.URL+"/v1/fees?shard="+strconv.Itoa(int(s+1)), nil)
		fees, _ := out["fees"].(map[string]any)
		want := mf.Shards[s].Fees
		if status != 200 || h.Get("X-Shard") != strconv.Itoa(int(s+1)) || fees["gasPrice"] != want.GasPrice.String() {
			t.Fatal("fees", s, status, out)
		}
	}
	if status, _, _ := call(t, "GET", gw.URL+"/v1/fees", nil); status != 400 {
		t.Fatal("fees without shard", status)
	}
	// Per-shard reads, failing over past the stopped member of shard 1.
	status, out, _ := call(t, "GET", gw.URL+"/v1/shards/1/blocks/abc?x=1", nil)
	if status != 200 || out["shard"] != float64(1) || out["path"] != "/v1/blocks/abc?x=1" {
		t.Fatal(status, out)
	}
	if status, _, _ = call(t, "GET", gw.URL+"/v1/shards/3/chain/head", nil); status != 404 {
		t.Fatal("unknown shard", status)
	}
	status, out, _ = call(t, "GET", gw.URL+"/v1/shards", nil)
	rows := out["shards"].([]any)
	if status != 200 || len(rows) != 2 || rows[1].(map[string]any)["reachable"] != true || rows[1].(map[string]any)["network"] != mf.Network(2) {
		t.Fatal(status, out)
	}
	if head := rows[0].(map[string]any)["head"].(map[string]any); head["data"] != nil || head["shard"] != float64(1) {
		t.Fatal("head", head)
	}
	// Transactions route by their Shard field.
	for s := range uint64(2) {
		raw, _ := wirecodec.Marshal(account.Transaction{Shard: account.ShardID(s + 1), Nonce: 1, Call: account.TransferCall([32]byte{}, assetcap.Units(1))})
		body, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(raw)})
		before := fakes[s].hits.Load()
		status, _, h := call(t, "POST", gw.URL+"/v1/transactions", body)
		if status != 200 || h.Get("X-Shard") != strconv.Itoa(int(s+1)) || fakes[s].hits.Load() != before+1 {
			t.Fatal("submit routing", s, status)
		}
	}
	raw, _ := wirecodec.Marshal(account.Transaction{Shard: account.ShardID(6), Nonce: 1, Call: account.TransferCall([32]byte{}, assetcap.Units(1))})
	body, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(raw)})
	if status, _, _ = call(t, "POST", gw.URL+"/v1/transactions", body); status != 422 {
		t.Fatal("shard outside platform", status)
	}
	if status, _, _ = call(t, "POST", gw.URL+"/v1/transactions", []byte(`{"data":"!"}`)); status != 400 {
		t.Fatal("garbage", status)
	}
	// Lookup by ID searches every shard unless ?shard= names one.
	status, out, h := call(t, "GET", gw.URL+"/v1/transactions/ab", nil)
	if status != 200 || out["shard"] != float64(2) || h.Get("X-Shard") != "2" {
		t.Fatal(status, out)
	}
	if status, _, _ = call(t, "GET", gw.URL+"/v1/transactions/ab?shard=1", nil); status != 404 {
		t.Fatal(status)
	}
	// A whole shard down: its requests fail, the other shard still serves.
	s1.Close()
	if status, _, _ = call(t, "GET", gw.URL+"/v1/accounts/"+addr+"?shard=2", nil); status != 502 {
		t.Fatal("down shard", status)
	}
	if status, _, _ = call(t, "GET", gw.URL+"/v1/accounts/"+addr+"?shard=1", nil); status != 200 {
		t.Fatal("live shard", status)
	}
	status, out, _ = call(t, "GET", gw.URL+"/v1/shards", nil)
	if rows = out["shards"].([]any); rows[1].(map[string]any)["reachable"] != false || rows[0].(map[string]any)["reachable"] != true {
		t.Fatal(out)
	}
}

// TestGatewayNeverReroutes: the signed Shard is final (protocol.md D4–D8);
// a 421 from the node is passed on, never followed to another shard.
func TestGatewayNeverReroutes(t *testing.T) {
	mf := &shard.Manifest{Version: shard.Version, Name: "gw", GenesisTime: 1700000000, Shards: []shard.Shard{{ID: 1}, {ID: 2}}}
	var hits [2]atomic.Int64
	srv := func(s int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits[s].Add(1)
			if s == 0 {
				w.WriteHeader(421)
				w.Write([]byte(`{"error":{"code":"wrong_shard","expected":1}}`))
				return
			}
			w.WriteHeader(202)
			w.Write([]byte(`{"id":"x"}`))
		}))
	}
	a, b := srv(0), srv(1)
	defer a.Close()
	defer b.Close()
	g, e := NewGateway(mf, [][]string{{a.URL}, {b.URL}}, http.DefaultClient)
	if e != nil {
		t.Fatal(e)
	}
	gw := httptest.NewServer(g.Handler())
	defer gw.Close()
	raw, _ := wirecodec.Marshal(account.Transaction{Shard: account.ShardID(1), Nonce: 1, Call: account.TransferCall([32]byte{}, assetcap.Units(1))})
	body, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(raw)})
	status, _, h := call(t, "POST", gw.URL+"/v1/transactions", body)
	if status != 421 || h.Get("X-Shard") != "1" || hits[0].Load() != 1 || hits[1].Load() != 0 {
		t.Fatal(status, h)
	}
	// A transaction without Shard is refused, never defaulted to shard 0.
	raw, _ = wirecodec.Marshal(account.Transaction{Nonce: 1, Call: account.TransferCall([32]byte{}, assetcap.Units(1))})
	body, _ = json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(raw)})
	if status, _, _ = call(t, "POST", gw.URL+"/v1/transactions", body); status != 422 || hits[0].Load() != 1 {
		t.Fatal("missing shard", status)
	}
}

// TestGatewayCarriesDeployTransactions: a contract deployment (up to
// account.MaxContractTransactionBytes, base64 in the body) passes the
// gateway; bodies above the limit are refused before routing.
func TestGatewayCarriesDeployTransactions(t *testing.T) {
	_, fakes, gw, _ := gatewayFixture(t)
	deploy := func(code int) []byte {
		raw, _ := wirecodec.Marshal(account.Transaction{Shard: account.ShardID(2), Nonce: 1, MaxFee: assetcap.Units(1), Call: account.DeployCall(bytes.Repeat([]byte{7}, code), 1)})
		body, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(raw)})
		return body
	}
	body := deploy(account.MaxCodeBytes)
	if len(body) <= 64<<10 {
		t.Fatal("test body does not exceed the old 64 KiB limit")
	}
	before := fakes[1].hits.Load()
	if status, _, h := call(t, "POST", gw.URL+"/v1/transactions", body); status != 200 || h.Get("X-Shard") != "2" || fakes[1].hits.Load() != before+1 {
		t.Fatalf("deploy of %d bytes: status %d", len(body), status)
	}
	big := deploy(maxGatewayBody)
	before = fakes[1].hits.Load()
	if status, _, _ := call(t, "POST", gw.URL+"/v1/transactions", big); status != 413 || fakes[1].hits.Load() != before {
		t.Fatalf("oversized body: status %d", status)
	}
}

func TestRejectNonAdjacentBeforeForwarding(t *testing.T) {
	_, fakes, gw, _ := gatewayFixture(t)
	for _, dst := range []*uint64{account.ShardID(0), account.ShardID(4)} {
		raw, _ := wirecodec.Marshal(account.Transaction{Shard: account.ShardID(2), Nonce: 1, Call: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: *dst, Amount: assetcap.Units(1)})})
		body, _ := json.Marshal(map[string][]byte{"data": raw})
		status, _, _ := call(t, "POST", gw.URL+"/v1/transactions", body)
		if status != 422 || fakes[1].hits.Load() != 0 {
			t.Fatal(status, dst)
		}
	}
}

type queryTransport func(*http.Request) (*http.Response, error)

func (f queryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestColdQueryBudget(t *testing.T) {
	mf, _, _, _ := gatewayFixture(t)
	for _, mode := range []string{"node error", "internal", "cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			status := 422
			if mode == "internal" {
				status = 500
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 50*time.Millisecond)
				defer stop()
			}
			calls := 0
			c := &http.Client{Timeout: 5 * time.Second, Transport: queryTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.RequestURI() != "/v1/contracts/query?at=abc" {
					t.Error(r.URL)
				}
				d, ok := r.Context().Deadline()
				if !ok || time.Until(d) > 35*time.Second || mode != "deadline" && time.Until(d) < 34*time.Second {
					t.Errorf("budget %v", time.Until(d))
				}
				if mode == "node error" || mode == "internal" {
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("invalid"))}, nil
				}
				if mode == "cancel" {
					cancel()
				}
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(time.Second):
					t.Fatal("lost cancellation")
					return nil, context.Canceled
				}
			})}
			g := routes{mf: mf, http: c, by: map[uint64]*upstream{1: {nodes: []string{"http://one", "http://two"}}}}
			r := httptest.NewRequestWithContext(ctx, "POST", "/v1/shards/1/contracts/query?at=abc", strings.NewReader("{}"))
			r.SetPathValue("id", "1")
			w := httptest.NewRecorder()
			g.contractQuery(w, r)
			if calls != 1 || c.Timeout != 5*time.Second || g.http != c {
				t.Fatal(calls, c.Timeout)
			}
			if mode == "node error" || mode == "internal" {
				if w.Code != status || w.Body.String() != "invalid" {
					t.Fatal(w)
				}
			} else if w.Code != 502 || !strings.Contains(w.Body.String(), ctx.Err().Error()) {
				t.Fatal(w)
			}
		})
	}
}

func TestPublicationProfileForPayingShard(t *testing.T) {
	mf, _, server, _ := gatewayFixture(t)
	client := gatewayclient.Gateway{BaseURL: server.URL}
	for _, window := range []uint64{0, 37} {
		mf.Contracts.SourceWindow = window
		p, err := client.SigningPlatform(t.Context(), 2)
		if err != nil {
			t.Fatal(err)
		}
		if p.Shards[0].Publication != nil {
			t.Fatal("unrequested shard carries signing data")
		}
		profile := p.Shards[1].Publication
		cfg, err := account.PublicationConfig(profile)
		if window == 0 {
			if profile != nil || err == nil {
				t.Fatal("disabled publication accepted")
			}
			continue
		}
		if err != nil || *cfg.Window != window {
			t.Fatal("wrong profile", err)
		}
		gas, err := cfg.PublishGas(100)
		if err != nil || gas != 900 {
			t.Fatal(gas, err)
		}
		profile.Compiler[0] ^= 1
		if _, err := account.PublicationConfig(profile); err == nil {
			t.Fatal("foreign compiler")
		}
		profile.Compiler[0] ^= 1
		profile.ByteGas++
		if _, err := account.PublicationConfig(profile); err == nil {
			t.Fatal("untrusted gas schedule")
		}
	}
}

func TestDynamicFeesLiveAndAnchored(t *testing.T) {
	mf, _, _, _ := gatewayFixture(t)
	mf.Shards[1].Dynamic = &shard.FeeBounds{Min: assetcap.Units(1), Max: assetcap.Units(10000)}
	anchor := strings.Repeat("b", 64)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/fees" {
			t.Error(r.URL)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"shard": 2, "at": anchor, "height": "60", "dynamic": true, "fees": map[string]any{"gasPrice": "875"}, "baseGasPrice": "875", "minGasPrice": "1", "maxGasPrice": "10000", "from": 61, "history": []any{map[string]any{"from": "61", "gasPrice": "875"}}})
	}))
	defer node.Close()
	gw, err := NewGateway(mf, [][]string{{node.URL}, {node.URL}}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()
	status, v, _ := call(t, "GET", srv.URL+"/v1/fees/history?shard=2&at="+anchor, nil)
	if status != 200 || v["baseGasPrice"] != "875" || v["history"] == nil {
		t.Fatal(status, v)
	}
	status, v, _ = call(t, "GET", srv.URL+"/v1/fees?shard=2&at="+strings.Repeat("a", 64), nil)
	if status != 502 {
		t.Fatal("foreign anchor accepted", status, v)
	}
	status, v, _ = call(t, "POST", srv.URL+"/v1/fees/estimate?shard=2", []byte(`{"gasLimit":"1"}`))
	if status != 200 || v["maxFee"] != "1094" || v["reservation"] != "875" {
		t.Fatal(status, v)
	}
	node.Close()
	status, v, _ = call(t, "GET", srv.URL+"/v1/fees?shard=2", nil)
	if status == 200 {
		t.Fatal("fell back to stale manifest", v)
	}
}
