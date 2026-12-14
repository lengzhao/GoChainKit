package main

import (
	"fmt"
	"net/http"
	_ "net/http/pprof" // registers /debug/pprof on http.DefaultServeMux
	"os"
)

// GOCHAINKIT_PPROF=<loopback addr> serves net/http/pprof for profiling a
// running node (benchmarks); unset, nothing listens.
func init() {
	addr := os.Getenv("GOCHAINKIT_PPROF")
	if addr == "" {
		return
	}
	go func() {
		if e := http.ListenAndServe(addr, nil); e != nil {
			fmt.Fprintln(os.Stderr, "pprof:", e)
		}
	}()
}
