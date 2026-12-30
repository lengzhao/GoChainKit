package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublicExplorer(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/json" {
			t.Error("missing JSON request")
		}
		if r.URL.Query().Get("legacy") != "" {
			w.Write([]byte("<h1>old page</h1>"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("forwarded private headers")
		}
		if r.Method == "POST" && r.PostFormValue("method") != "Read" {
			t.Error("missing view method")
		}
		if r.URL.Query().Get("download") == "abi" {
			w.Header().Set("Content-Disposition", "attachment; filename=test.json")
		}
		w.Write([]byte(r.URL.RequestURI()))
	}))
	defer upstream.Close()
	t.Setenv("GCK_EXPLORER", upstream.URL)
	for _, c := range []struct {
		method, path, from string
		status             int
	}{
		{"GET", "/", "", 200}, {"GET", "/?legacy=1", "", 502}, {"GET", "/contracts?download=abi", "", 200}, {"POST", "/contracts?at=123", origin, 200}, {"POST", "/contracts", "", 403}, {"POST", "/search", origin, 403}, {"GET", "/prepare", "", 404},
	} {
		req := httptest.NewRequest(c.method, origin+"/explorer"+c.path, strings.NewReader("method=Read"))
		req.Header.Set("Origin", c.from)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Cookie", "session=example")
		req.Header.Set("Authorization", "example")
		w := httptest.NewRecorder()
		newServer().ServeHTTP(w, req)
		if w.Code != c.status || w.Code == 200 && w.Body.String() != c.path {
			t.Error(c, w.Code, w.Body.String())
		}
		if strings.Contains(c.path, "download") && w.Header().Get("Content-Disposition") == "" {
			t.Error("missing download")
		}
	}
}
