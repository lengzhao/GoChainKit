package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
	address, at := strings.Repeat("a", 64), strings.Repeat("b", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("at") != at {
			t.Error("lost anchor")
		}
		switch strings.TrimPrefix(r.URL.Path, "/v1/shards/2/contracts/") {
		case address:
			fmt.Fprintf(w, `{"at":"%s","contract":{"address":"%s","status":"Active"},"canQuery":true}`, at, address)
		case address + "/source":
			fmt.Fprintf(w, `{"at":"%s","source":"YQ=="}`, at)
		case address + "/abi":
			fmt.Fprintf(w, `{"at":"%s","abi":{"version":3,"functions":[{"name":"Write"},{"name":"Get","view":true,"inputs":[{"name":"key","type":"string"}]}]}}`, at)
		case "query":
			fmt.Fprintf(w, `{"at":"%s","result":{"status":"success"},"value":42}`, address)
		default:
			t.Error(r.URL)
		}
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
