package main

import (
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

var explorerPath = regexp.MustCompile(`^/(?:search|contracts|(?:address|tx|block)/[A-Fa-f0-9]{64})?$`)
var explorerHTTP = &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Forward only public Explorer routes. Wallet headers and credentials stay local.
func serveExplorer(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/explorer")
	if !explorerPath.MatchString(path) {
		http.NotFound(w, r)
		return
	}
	var body io.Reader
	if r.Method != "GET" {
		if r.Method != "POST" || path != "/contracts" || r.Header.Get("Origin") != origin || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			http.Error(w, "invalid explorer request", http.StatusForbidden)
			return
		}
		body = http.MaxBytesReader(w, r.Body, 256<<10)
	}
	base := strings.TrimRight(os.Getenv("GCK_EXPLORER"), "/")
	if base == "" {
		base = "http://127.0.0.1:18727"
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, base+path, body)
	if err != nil {
		http.Error(w, "invalid explorer configuration", 500)
		return
	}
	req.URL.RawQuery = r.URL.RawQuery
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := explorerHTTP.Do(req)
	if err != nil {
		http.Error(w, "Explorer unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]) != "application/json" {
		http.Error(w, "Explorer JSON API unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if resp.Header.Get("Content-Disposition") != "" && path == "/contracts" && r.URL.Query().Get("download") == "abi" {
		w.Header().Set("Content-Disposition", resp.Header.Get("Content-Disposition"))
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}
