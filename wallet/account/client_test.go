package accountwallet_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/account"
	g "github.com/lengzhao/GoChainKit/wallet/account"
	gckgw "github.com/lengzhao/GoChainKit/wallet/account/gateway"
)

func TestGatewayEvidence(t *testing.T) {
	for _, scenario := range []string{"valid", "wrong header", "wrong address", "overflow", "wrong transaction", "api error", "duplicate"} {
		t.Run(scenario, func(t *testing.T) {
			addr := bob()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch scenario {
				case "wrong transaction":
					fmt.Fprint(w, `{"id":"foreign","status":"confirmed"}`)
				case "api error":
					w.WriteHeader(404)
					fmt.Fprint(w, `{"error":{"code":"not_found"}}`)
				case "duplicate":
					fmt.Fprint(w, `{"id":"abc","status":"confirmed","blockId":"block"}`)
				default:
					w.Header().Set("X-Shard", "1")
					if scenario == "wrong header" {
						w.Header().Set("X-Shard", "2")
					}
					address := fmt.Sprintf("%x", addr[:])
					if scenario == "wrong address" {
						address = "other"
					}
					balance := "42"
					if scenario == "overflow" {
						balance = "18446744073709551616"
					}
					json.NewEncoder(w).Encode(map[string]any{"nonce": "1", "balance": balance, "address": address})
				}
			}))
			defer server.Close()
			gw := gckgw.Gateway{Base: server.URL, HTTP: server.Client()}
			switch scenario {
			case "wrong transaction":
				if _, err := gw.Transaction(t.Context(), "abc", 1); err == nil {
					t.Fatal("foreign transaction accepted")
				}
			case "api error":
				_, err := gw.Receipt(t.Context(), "abc", 1)
				var api *gckgw.APIError
				if !errors.As(err, &api) || api.Status != 404 || api.Code != "not_found" {
					t.Fatal(err)
				}
			case "duplicate":
				a, err := gw.Submit(t.Context(), g.Signed{ID: "abc", Shard: 1})
				if err != nil || a.Status != "confirmed" {
					t.Fatal(a, err)
				}
			default:
				state, err := gw.Account(t.Context(), 1, addr)
				if scenario == "valid" {
					if err != nil || state.Shard != 1 || state.Balance != 42 || state.Nonce != 1 {
						t.Fatal(state, err)
					}
				} else if err == nil {
					t.Fatal("unbound account state accepted")
				}
			}
		})
	}
}

func TestSignedShardBinding(t *testing.T) {
	n, a, signer := setup(t)
	s, err := g.Sign(t.Context(), n.p, a, transfer(1, 1, 2), signer)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := (g.Signed{Data: s.Data}).Decode()
	if err != nil || wire.Shard == nil || *wire.Shard != 1 {
		t.Fatal(wire, err)
	}
	submission := s.Submission()
	submission.Shard = 0
	if _, err := g.DecodeSigned(submission); err == nil {
		t.Fatal("routed submission must name its shard")
	}
	s.Shard = 2
	if _, err := s.Decode(); err == nil {
		t.Fatal("accepted shard different from encoded transaction")
	}
}

func TestWaitBindsReceiptLocation(t *testing.T) {
	n, a, signer := setup(t)
	signed, err := g.Sign(t.Context(), n.p, a, transfer(1, 1, 2), signer)
	if err != nil {
		t.Fatal(err)
	}
	data, err := wirecodec.Marshal(account.Receipt{Status: account.StatusSuccess, GasUsed: 7})
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"valid", "different block", "different index", "different shard"} {
		t.Run(scenario, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				v := map[string]any{"id": signed.ID, "blockId": "block", "index": "1"}
				if strings.HasPrefix(r.URL.Path, "/v1/transactions/") {
					v["status"] = "confirmed"
				} else {
					w.Header().Set("X-Shard", "1")
					v["data"] = data
					switch scenario {
					case "different block":
						v["blockId"] = "other"
					case "different index":
						v["index"] = "2"
					case "different shard":
						v["shard"] = 2
					}
				}
				json.NewEncoder(w).Encode(v)
			}))
			defer server.Close()
			gw := gckgw.Gateway{Base: server.URL, HTTP: server.Client()}
			r, err := gw.Wait(t.Context(), signed)
			if scenario == "valid" {
				if err != nil || !r.Transfer || r.Index != 1 || r.Contract == nil || r.Contract.GasUsed != 7 {
					t.Fatal(r, err)
				}
			} else if err == nil {
				t.Fatal("accepted mismatched receipt")
			}
		})
	}
}
