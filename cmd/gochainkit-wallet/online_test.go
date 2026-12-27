package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOnlineContract(t *testing.T) {
	addr := strings.Repeat("01", 32)
	const abi = `{"version":3}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.RequestURI {
		case "GET /v1/shards/2/contracts/" + addr + "/abi?at=ab":
			fmt.Fprintf(w, `{"at":"ab","contract":{"address":"%s","status":"Active","abiHash":"%x"},"abi":%s}`, addr, sha256.Sum256([]byte(abi)), abi)
		case "POST /v1/shards/2/contracts/query?at=ab":
			fmt.Fprint(w, `{"at":"ab","value":"1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "abi")
	for _, args := range [][]string{{"export-abi", "--out", path}, {"view", "--function", "Read", "--gas", "1000000"}} {
		var b bytes.Buffer
		if err := runAccount(append(args, "--api", srv.URL, "--contract", addr, "--shard", "2", "--at", "ab"), &b, bytes.NewReader(nil)); err != nil {
			t.Fatal(err)
		}
	}
	if data, e := os.ReadFile(path); e != nil || string(data) != abi {
		t.Fatal(e, string(data))
	}
}
