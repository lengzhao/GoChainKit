// Package httpapi implements bounded JSON requests to a node or gateway.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	BaseURL string
	HTTP    *http.Client
}

func New(base string) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("valid HTTP API URL required")
	}
	return &Client{strings.TrimRight(base, "/"), &http.Client{Timeout: 15 * time.Second}}, nil
}

// APIError is a non-2xx gateway or node answer.
type APIError struct {
	Status int
	Code   string
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, strings.TrimSpace(e.Body))
}

func (g *Client) Request(ctx context.Context, method, path string, in, out any) error {
	return g.RequestChecked(ctx, method, path, in, out, nil)
}

// RequestChecked validates successful response headers before decoding the body.
// Non-2xx responses retain their APIError even when routing headers are absent.
func (g *Client) RequestChecked(ctx context.Context, method, path string, in, out any, check func(http.Header) error) error {
	var body io.Reader
	if in != nil {
		data, e := json.Marshal(in)
		if e != nil {
			return e
		}
		body = bytes.NewReader(data)
	}
	req, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(g.BaseURL, "/")+path, body)
	if e != nil {
		return e
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := g.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, e := client.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	data, e := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if e != nil {
		return e
	}
	if len(data) > 8<<20 {
		return fmt.Errorf("API response too large")
	}
	if resp.StatusCode/100 != 2 {
		var wire struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(data, &wire)
		return &APIError{Status: resp.StatusCode, Code: wire.Error.Code, Body: string(data)}
	}
	if check != nil {
		if err := check(resp.Header); err != nil {
			return err
		}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}
