package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPprofListensOnLoopbackOnly(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", ":0", "[::]:0", "192.0.2.1:0", "example.com:0", "no-port"} {
		if ln, e := listenPprof(addr); e == nil {
			ln.Close()
			t.Fatalf("%s accepted", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0", "localhost:0"} {
		ln, e := listenPprof(addr)
		if e != nil {
			t.Fatalf("%s: %v", addr, e)
		}
		ln.Close()
	}
}

func TestPprofUsesOwnMux(t *testing.T) {
	// The default mux carries no profiling handlers.
	rec := httptest.NewRecorder()
	http.DefaultServeMux.ServeHTTP(rec, httptest.NewRequest("GET", "/debug/pprof/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("default mux serves pprof: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	pprofMux().ServeHTTP(rec, httptest.NewRequest("GET", "/debug/pprof/goroutine", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("pprof mux: %d", rec.Code)
	}
}
