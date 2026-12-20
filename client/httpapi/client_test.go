package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBoundedResponsesAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/error":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":{"code":"missing"}}`)
		case "/overflow":
			io.WriteString(w, "{}"+strings.Repeat(" ", 8<<20))
		default:
			io.WriteString(w, "{}")
		}
	}))
	defer srv.Close()
	c, err := New(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	var out struct{}
	if err := c.Request(t.Context(), "GET", "/ok", nil, &out); err != nil {
		t.Fatal(err)
	}
	var api *APIError
	if err := c.Request(t.Context(), "GET", "/error", nil, &out); !errors.As(err, &api) || api.Status != 404 || api.Code != "missing" {
		t.Fatal(err)
	}
	rejected := errors.New("unexpected routing header")
	check := func(http.Header) error { return rejected }
	if err := c.RequestChecked(t.Context(), "GET", "/error", nil, &out, check); !errors.As(err, &api) || api.Status != 404 || api.Code != "missing" {
		t.Fatalf("header check masked API error: %v", err)
	}
	if err := c.RequestChecked(t.Context(), "GET", "/ok", nil, &out, check); !errors.Is(err, rejected) {
		t.Fatalf("ignored header check: %v", err)
	}
	if err := c.Request(t.Context(), "GET", "/overflow", nil, &out); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatal("accepted truncated response", err)
	}
}
