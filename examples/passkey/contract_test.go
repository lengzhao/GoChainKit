package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lengzhao/GoChainKit/model/account"
	g "github.com/lengzhao/GoChainKit/wallet/account"
	gckgw "github.com/lengzhao/GoChainKit/wallet/account/gateway"
)

func TestContractDetail(t *testing.T) {
	cfg := account.SourceConfig{Compiler: [32]byte{1}, Runtime: [32]byte{2}}
	src := []byte("package contract\r\n//vm:view\r\nfunc Read() uint64{return 1}\r\n")
	abi := []byte(`{"version":3,"functions":[]}`)
	a, e := g.Preview(src, cfg)
	if e != nil {
		t.Fatal(e)
	}
	hex := func(x any) string { return fmt.Sprintf("%x", x) }
	addr := hex(a[:])
	for _, scenario := range []string{"Active", "Pending", "Rejected", "source", "abi", "anchor", "shard", "late", "chain"} {
		t.Run(scenario, func(t *testing.T) {
			status, height := "Active", 31
			switch scenario {
			case "Pending":
				status, height = "Pending", 2
			case "Rejected":
				status = "Rejected"
			case "late":
				status = "Pending"
			}
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				root := "/v1/shards/1/contracts/" + addr
				if r.URL.Path != root && r.URL.Query().Get("at") != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
					t.Error("missing anchor")
				}
				v := map[string]any{"at": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "height": height, "contract": map[string]any{"address": addr, "compiler": hex(cfg.Compiler), "runtime": hex(cfg.Runtime), "published": 1, "window": 30, "due": 31, "status": status, "sourceHash": hex(sha256.Sum256(src)), "abiHash": hex(sha256.Sum256(abi))}}
				switch r.URL.Path {
				case root:
					if scenario == "shard" {
						v["shard"] = 2
					}
				case root + "/source":
					v["source"] = src
					if scenario == "source" {
						v["source"] = []byte("changed")
					}
				case root + "/abi":
					v["abi"] = json.RawMessage(abi)
					if scenario == "abi" {
						v["abi"] = json.RawMessage("{}")
					}
				case "/v1/shards/1/accounts/" + addr:
					v["address"] = addr
					v["balance"] = "18446744073709551616"
					if scenario == "anchor" {
						v["at"] = "bb"
					}
				default:
					t.Error(r.URL.Path)
				}
				json.NewEncoder(w).Encode(v)
			}))
			defer gw.Close()
			s := server{gateway: &gckgw.Gateway{Base: gw.URL}, p: &g.Platform{Platform: "01", Shards: []g.Shard{{ID: 1, Chain: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}}
			chain := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			if scenario == "chain" {
				chain = "bb"
			}
			rec := httptest.NewRecorder()
			s.contractDetail(rec, httptest.NewRequest("GET", "/api/contract?shard=1&chain="+chain+"&platform="+s.p.ChainID()+"&address="+addr, nil))
			if scenario != status {
				if rec.Code == 200 {
					t.Fatal("accepted invalid snapshot")
				}
				return
			}
			var d struct {
				Source, ABI []byte
				Balance     string
			}
			if json.Unmarshal(rec.Body.Bytes(), &d) != nil || !bytes.Equal(d.Source, src) || d.Balance != "18446744073709551616" || (status == "Active" && !bytes.Equal(d.ABI, abi)) || (status != "Active" && d.ABI != nil) {
				t.Fatal(rec.Body.String())
			}
		})
	}
}

func TestContractLookupFailure(t *testing.T) {
	addr := fmt.Sprintf("%064x", 1)
	for _, tc := range []struct {
		name, suffix string
		status       int
		code         string
		want         int
		message      string
	}{
		{"missing", "", 404, "not_found", 404, "当前分片 2 未部署该合约"},
		{"route", "", 404, "unknown_route", 502, "node unavailable"},
		{"node", "", 503, "not_found", 502, "node unavailable"},
		{"source", "/source", 404, "not_found", 502, "node unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := "/v1/shards/2/contracts/" + addr
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == root+tc.suffix {
					w.WriteHeader(tc.status)
					fmt.Fprintf(w, `{"error":{"code":%q}}`, tc.code)
					return
				}
				if r.URL.Path != root {
					t.Error(r.URL.Path)
				}
				fmt.Fprintf(w, `{"at":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","contract":{"address":%q}}`, addr)
			}))
			defer gw.Close()
			s := server{gateway: &gckgw.Gateway{Base: gw.URL}, p: &g.Platform{Platform: "01", Shards: []g.Shard{{ID: 2, Chain: "bb"}}}}
			rec := httptest.NewRecorder()
			s.contractDetail(rec, httptest.NewRequest("GET", "/api/contract?shard=2&chain=bb&platform="+s.p.ChainID()+"&address="+addr, nil))
			if rec.Code != tc.want || !bytes.Contains(rec.Body.Bytes(), []byte(tc.message)) {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
