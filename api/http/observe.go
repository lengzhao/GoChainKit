package http

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/cap/observe"
)

// routeSlot carries the matched ServeMux pattern from inside the bounded host
// (which replaces the request) back to the outer observing handler.
type routeSlot struct{ pattern string }
type routeSlotKey struct{}

// recordRoute wraps the mux; ServeMux sets Request.Pattern on the request it
// serves, which is read after routing completes.
func recordRoute(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if slot, ok := r.Context().Value(routeSlotKey{}).(*routeSlot); ok {
			slot.pattern = r.Pattern
		}
	})
}

// RouteLabel converts a ServeMux pattern to a bounded route label: the method
// prefix is dropped and an empty pattern (no route matched) becomes "unmatched".
func RouteLabel(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		pattern = strings.TrimLeft(pattern[i+1:], " \t")
	}
	return pattern
}

// observeRequests reports every request with its final status and latency.
func observeRequests(obs observe.HTTPObserver) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			slot := &routeSlot{}
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), routeSlotKey{}, slot)))
			status := sw.status
			if status == 0 {
				status = http.StatusOK
			}
			obs.HTTPRequest(RouteLabel(slot.pattern), r.Method, status, time.Since(start))
		})
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}
func (s *statusWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
