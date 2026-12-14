package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime/pprof"
	"strconv"
	"time"
)

// GOCHAINKIT_PPROF=<loopback host:port> serves runtime profiles of a running
// node for benchmarks; unset, nothing listens. Only loopback addresses are
// accepted, and the handlers live on their own mux so they are never exposed
// through another server.
func init() {
	addr := os.Getenv("GOCHAINKIT_PPROF")
	if addr == "" {
		return
	}
	ln, e := listenPprof(addr)
	if e != nil {
		fmt.Fprintln(os.Stderr, "pprof:", e)
		os.Exit(2)
	}
	go func() { _ = http.Serve(ln, pprofMux()) }()
}

func listenPprof(addr string) (net.Listener, error) {
	host, _, e := net.SplitHostPort(addr)
	if e != nil {
		return nil, fmt.Errorf("GOCHAINKIT_PPROF %q: %w", addr, e)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("GOCHAINKIT_PPROF %q: only loopback addresses are allowed", addr)
	}
	ln, e := net.Listen("tcp", addr)
	if e != nil {
		return nil, e
	}
	if ip := ln.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
		ln.Close()
		return nil, fmt.Errorf("GOCHAINKIT_PPROF %q resolved to non-loopback %s", addr, ip)
	}
	return ln, nil
}

// pprofMux serves CPU profiles and named runtime profiles. It uses
// runtime/pprof directly: importing net/http/pprof would also register the
// handlers on http.DefaultServeMux.
func pprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/profile", func(w http.ResponseWriter, r *http.Request) {
		seconds, e := strconv.Atoi(r.URL.Query().Get("seconds"))
		if e != nil || seconds <= 0 || seconds > 300 {
			seconds = 30
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		if e = pprof.StartCPUProfile(w); e != nil {
			http.Error(w, e.Error(), http.StatusConflict)
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(time.Duration(seconds) * time.Second):
		}
		pprof.StopCPUProfile()
	})
	mux.HandleFunc("GET /debug/pprof/{name}", func(w http.ResponseWriter, r *http.Request) {
		p := pprof.Lookup(r.PathValue("name"))
		if p == nil {
			http.NotFound(w, r)
			return
		}
		debug, _ := strconv.Atoi(r.URL.Query().Get("debug"))
		w.Header().Set("Content-Type", "application/octet-stream")
		_ = p.WriteTo(w, debug)
	})
	return mux
}
