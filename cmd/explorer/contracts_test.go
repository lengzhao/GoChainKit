package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/model/account"
)

type budgetTransport struct{ t *testing.T }

func (b budgetTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	d, ok := r.Context().Deadline()
	want := 3 * time.Second
	if r.Method == "POST" {
		want = 40 * time.Second
	}
	if left := time.Until(d); !ok || left > want || left < want-time.Second {
		b.t.Errorf("%s budget %v", r.Method, left)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestContractForms(t *testing.T) {
	at := strings.Repeat("b", 64)
	src := []byte("package contract")
	abi := json.RawMessage(`{"version":3,"functions":[{"name":"Write"},{"name":"Get","view":true,"inputs":[{"name":"key","type":"string"}]}]}`)
	pub := account.Publication{Version: 1, Source: src, Compiler: [32]byte{1}, Runtime: [32]byte{2}}
	address := fmt.Sprintf("%x", pub.Address())
	meta := map[string]any{"address": address, "status": "Active", "compiler": fmt.Sprintf("%x", pub.Compiler), "runtime": fmt.Sprintf("%x", pub.Runtime), "sourceHash": fmt.Sprintf("%x", sha256.Sum256(src)), "abiHash": fmt.Sprintf("%x", sha256.Sum256(abi))}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/chain/finality/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("at") != at {
			t.Error("lost anchor")
		}
		data := map[string]any{"at": at, "contract": meta}
		switch strings.TrimPrefix(r.URL.Path, "/v1/shards/2/contracts/") {
		case address:
		case address + "/source":
			data["source"] = src
		case address + "/abi":
			data["abi"] = abi
		case "query":
			fmt.Fprintf(w, `{"at":"%s","result":{"status":"success"},"value":42}`, address)
			return
		default:
			t.Error(r.URL)
		}
		json.NewEncoder(w).Encode(data)
	}))
	defer server.Close()
	app := newExplorer(server.URL + "/v1/shards")
	app.api.HTTP.Transport = budgetTransport{t}
	path := "/contracts?shard=2&address=" + address + "&at=" + at
	r := httptest.NewRequest("GET", path+"&download=abi", nil)
	r.Header.Set("Accept", "application/json")
	out := httptest.NewRecorder()
	app.contracts(out, r)
	if out.Code != 200 || out.Header().Get("Content-Disposition") == "" || !strings.Contains(out.Body.String(), `"version":3`) {
		t.Fatal("ABI download", out.Body)
	}
	for body, want := range map[string]int{"method=Write": 400, "method=Get": 400, "method=Unknown": 400, "method=Get&param=bad": 400, "method=Get&param=%22a%22": 502} {
		r := httptest.NewRequest("POST", "/contracts?shard=2&address="+address+"&at="+at, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		app.contracts(w, r)
		s := w.Body.String()
		if !strings.Contains(s, "http://localhost:18725/#contract/2/"+address) || strings.Contains(s, "parent.postMessage") {
			t.Fatal(s)
		}
		if w.Code != want || !strings.Contains(s, "key (string)") || strings.Contains(s, "调用 Write") || strings.Contains(s, "<output>") || want == 502 && !strings.Contains(s, "锚点不匹配") {
			t.Fatal(w.Code, s)
		}
		r = httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Accept", "application/json")
		out := httptest.NewRecorder()
		app.contracts(out, r)
		var doc struct{ Data contractPage }
		if out.Code != want || json.Unmarshal(out.Body.Bytes(), &doc) != nil || doc.Data.Error == "" || doc.Data.At != at || !doc.Data.HasABI || len(doc.Data.Views) != 1 || doc.Data.Views[0].Name != "Get" || strings.Contains(out.Body.String(), `"ABI":`) {
			t.Fatalf("view JSON: %s", out.Body)
		}

	}
}

func TestNativeDirectory(t *testing.T) {
	entries := nativeDirectory()
	if len(entries) != 7 {
		t.Fatal(entries)
	}
	for i, e := range entries {
		if e.Address != fmt.Sprintf("ff47434b%056x", i+1) || len(e.Methods) == 0 || !slices.IsSortedFunc(e.Methods, func(a, b nativeMethod) int { return strings.Compare(a.Name, b.Name) }) {
			t.Fatal(e)
		}
	}
	if !slices.ContainsFunc(entries[5].Methods, func(m nativeMethod) bool { return m.Name == "BalanceOf" && m.Read }) {
		t.Fatal(entries[5])
	}
	w := httptest.NewRecorder()
	respond(w, httptest.NewRequest("GET", "/contracts", nil), 200, "contracts", contractPage{Shard: "2", Index: true, Systems: entries})
	if !strings.Contains(w.Body.String(), "shard=2&address="+entries[5].Address) {
		t.Fatal(w.Body.String()[max(0, w.Body.Len()-650):])
	}
}

func TestNativeRead(t *testing.T) {
	entries := nativeDirectory()
	at, addr := strings.Repeat("a", 64), strings.Repeat("b", 64)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/2/system/" + entries[2].Address + "/GetSupply", "/2/system/" + entries[0].Address + "/GetShard?id=7":
			fmt.Fprintf(w, `{"at":"%s","result":18446744073709551615}`, at)
		case "/2/accounts/" + addr:
			fmt.Fprintf(w, `{"at":"%s","address":"%s","balance":"42"}`, at, addr)
		default:
			t.Error(r.URL)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	rd := newExplorer(api.URL).reader("2")
	for _, tc := range []struct {
		index           int
		name, arg, want string
	}{
		{2, "GetSupply", "", "18446744073709551615"}, {0, "GetShard", "7", "18446744073709551615"}, {5, "BalanceOf", addr, `"42"`},
		{0, "GetShard", "0", ""}, {5, "Transfer", "", ""}, {5, "BalanceOf", "abc", ""}, {2, "GetSupply", "unexpected", ""},
	} {
		anchor, result, err := rd.nativeRead(t.Context(), entries[tc.index], tc.name, tc.arg)
		if (err == nil) != (tc.want != "") || result != tc.want || (err == nil && anchor != at) {
			t.Fatal(tc, anchor, result, err)
		}
	}
}

func TestSystemAmountDisplay(t *testing.T) {
	entries := nativeDirectory()
	if got := displayResult(entries[0], "GetCreateFee", `"1000000"`); got != "0.000000000001 GCK" {
		t.Fatal(got)
	}
	got := displayResult(entries[2], "GetSupply", `{"In":"1000000000000000001","Out":"0","Burned":"1"}`)
	for _, want := range []string{"跨片流入 1.000000000000000001 GCK", "跨片流出 0 GCK", "已销毁 0.000000000000000001 GCK"} {
		if !strings.Contains(got, want) {
			t.Fatal(got)
		}
	}
}
