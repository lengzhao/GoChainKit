package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/model/account"
	kit "github.com/lengzhao/GoChainKit/wallet/account"
)

func TestContractFormSnapshot(t *testing.T) {
	cfg := account.SourceConfig{Compiler: [32]byte{1}, Runtime: [32]byte{2}}
	src := []byte("package contract")
	address, err := kit.Preview(src, cfg)
	if err != nil {
		t.Fatal(err)
	}
	target := fmt.Sprintf("%x", address)
	at := strings.Repeat("ab", 32)
	abi := json.RawMessage(`{"version":3,"functions":[{"name":"Read","view":true},{"name":"Write","inputs":[{"name":"count","type":"uint64"}]}]}`)
	root := "/v1/shards/2/contracts/"
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != root+target && r.URL.Query().Get("at") != at {
			t.Error("lost snapshot")
		}
		out := object{"at": at, "shard": 2, "contract": object{"address": target, "status": "Active", "compiler": fmt.Sprintf("%x", cfg.Compiler), "runtime": fmt.Sprintf("%x", cfg.Runtime), "sourceHash": fmt.Sprintf("%x", sha256.Sum256(src)), "abiHash": fmt.Sprintf("%x", sha256.Sum256(abi))}}
		switch r.URL.Path {
		case root + target:
		case root + target + "/source":
			out["source"] = src
		case root + target + "/abi":
			out["abi"] = abi
		case root + "query":
			var input struct{ Method string }
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&input) != nil || input.Method != "Read" {
				t.Error("unexpected view request")
			}
			out["result"] = object{"status": "success"}
		default:
			t.Error(r.URL)
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer h.Close()
	s := newServer()
	s.gw.BaseURL = h.URL
	q := contractInput{Target: target, Shard: 2, Gas: 1000000}
	info, err := s.inspect(t.Context(), "inspect", nil, &q)
	if err != nil {
		t.Fatal(err)
	}
	if info.(object)["source"] != string(src) {
		t.Fatal("missing snapshot source")
	}
	methods := info.(object)["methods"].([]methodInfo)
	if len(methods) != 2 || !methods[0].View || methods[1].Inputs[0].Name != "count" {
		t.Fatal(methods)
	}
	q.At = at
	q.Method = "Read"
	if _, err = s.inspect(t.Context(), "view", nil, &q); err != nil {
		t.Fatal(err)
	}
	q.Method = "Write"
	if _, err = s.inspect(t.Context(), "view", nil, &q); err == nil {
		t.Fatal("write accepted as read")
	}
}
