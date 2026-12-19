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
	if err := c.Request(t.Context(), "GET", "/overflow", nil, &out); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatal("accepted truncated response", err)
	}
}
