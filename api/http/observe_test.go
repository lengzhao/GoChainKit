package http

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"

	metrics "github.com/lengzhao/GoChainKit/api/metrics"
)

func TestRequestMetricsUseRouteTemplates(t *testing.T) {
	reg := metrics.New()
	s, e := New(Config{}, Deps{Query: service(t), Observer: reg})
	if e != nil {
		t.Fatal(e)
	}
	for _, tt := range []struct {
		method, path string
		status       int
	}{{"GET", "/v1/chain/head", 200}, {"GET", "/v1/blocks/zz", 400}, {"GET", "/v1/blocks/aa", 404}, {"GET", "/missing/1", 404}, {"GET", "/missing/2", 404}, {"POST", "/v1/node", 405}, {"BREW", "/v1/node", 405}} {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, nil))
		if w.Code != tt.status {
			t.Fatalf("%s %s: %d", tt.method, tt.path, w.Code)
		}
	}
	var b bytes.Buffer
	if e = reg.WriteMetrics(&b); e != nil {
		t.Fatal(e)
	}
	body := b.String()
	for _, want := range []string{
		`gochainkit_http_requests_total{route="/v1/chain/head",method="GET",status="200"} 1`,
		`gochainkit_http_requests_total{route="/v1/blocks/{id}",method="GET",status="400"} 1`,
		`gochainkit_http_requests_total{route="/v1/blocks/{id}",method="GET",status="404"} 1`,
		`gochainkit_http_requests_total{route="unmatched",method="GET",status="404"} 2`,
		`gochainkit_http_requests_total{route="unmatched",method="POST",status="405"} 1`,
		`gochainkit_http_requests_total{route="unmatched",method="other",status="405"} 1`,
		`gochainkit_http_request_duration_seconds_count{route="/v1/blocks/{id}",method="GET"} 2`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Fatalf("missing %q in\n%s", want, body)
		}
	}
	if strings.Contains(body, "/missing") || strings.Contains(body, "/v1/blocks/aa") {
		t.Fatal("raw request path leaked into labels")
	}
}

func TestRouteLabel(t *testing.T) {
	for in, want := range map[string]string{"": "unmatched", "GET /v1/blocks/{id}": "/v1/blocks/{id}", "/plain": "/plain", "POST example.com/x": "example.com/x"} {
		if got := RouteLabel(in); got != want {
			t.Fatalf("%q: %q want %q", in, got, want)
		}
	}
}
