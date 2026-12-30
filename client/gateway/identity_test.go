package gateway

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/client/httpapi"
)

func TestGatewayRejectsForeignTransactionEvidence(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Shard", "1")
		switch r.URL.Path {
		case "/v1/transactions/tx":
			w.Write([]byte(`{"id":"tx","blockId":"old","status":"confirmed","index":"0"}`))
		case "/v1/shards/1/receipts/tx":
			w.Write([]byte(`{"id":"tx","blockId":"new","index":"0"}`))
		default:
			w.Write([]byte(`{"id":"foreign","status":"accepted"}`))
		}
	}))
	defer srv.Close()
	g := Gateway{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := g.Submit(ctx, query.Signed{ID: "tx", Shard: 1}); err == nil {
		t.Fatal("accepted foreign admission")
	}
	if _, err := g.Transaction(ctx, "another", 1); err == nil {
		t.Fatal("accepted foreign transaction")
	}
	if _, err := g.Receipt(ctx, "another", 1); err == nil {
		t.Fatal("accepted foreign receipt")
	}
	if _, err := g.Wait(ctx, "tx", 1); err == nil {
		t.Fatal("accepted receipt from another block")
	}
}

func TestShardResponseIdentity(t *testing.T) {
	addr := asset.Address{0xab}
	owner := hex.EncodeToString(addr[:])
	for _, tc := range []struct {
		name, address        string
		headers              []string
		accountOK, receiptOK bool
	}{
		{"valid", strings.ToUpper(owner), []string{"1"}, true, true},
		{"other address", strings.Repeat("00", 32), []string{"1"}, false, true},
		{"missing address", "", []string{"1"}, false, true},
		{"foreign shard", owner, []string{"2"}, false, false},
		{"missing shard", owner, nil, false, false},
		{"duplicate shard", owner, []string{"1", "2"}, false, false},
		{"malformed shard", owner, []string{"one"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, v := range tc.headers {
					w.Header().Add("X-Shard", v)
				}
				if strings.Contains(r.URL.Path, "/accounts/") {
					fmt.Fprintf(w, `{"address":"%s","nonce":"9","balance":"123"}`, tc.address)
					return
				}
				w.Write([]byte(`{"id":"tx","blockId":"block","data":"AQ==","index":"0"}`))
			}))
			defer srv.Close()
			g := Gateway{BaseURL: srv.URL, HTTP: srv.Client()}
			a, err := g.Account(t.Context(), 1, addr)
			if (err == nil) != tc.accountOK || (err != nil && a.Nonce != 0) {
				t.Errorf("account: %+v %v", a, err)
			}
			b, err := g.Receipt(t.Context(), "tx", 1)
			if (err == nil) != tc.receiptOK || (err != nil && b.Data != nil) {
				t.Errorf("receipt: %+v %v", b, err)
			}
		})
	}
}

type timeoutTransport struct {
	calls  []string
	status string
}

func (r *timeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls = append(r.calls, req.Method+" "+req.URL.RequestURI())
	if req.Method == "POST" {
		return nil, context.DeadlineExceeded
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"abc","status":"%s"}`, r.status)))}, nil
}
func TestTimeoutLookup(t *testing.T) {
	for _, status := range []string{"pending", "confirmed", "unknown"} {
		tr := &timeoutTransport{status: status}
		g := Gateway{BaseURL: "http://example.invalid", HTTP: &http.Client{Transport: tr}}
		a, err := g.SubmitWithLookup(t.Context(), query.Signed{ID: "abc", Shard: 2, Data: "AA=="})
		if strings.Join(tr.calls, ",") != "POST /v1/transactions,GET /v1/transactions/abc?shard=2" || (err != nil) != (status == "unknown") || err == nil && a.Status != status {
			t.Fatal(tr.calls, a, err)
		}
	}
}

func TestHTTPTimeoutLookup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		post, get  int
		id, status string
		recover    bool
	}{
		{"disconnected", 502, 200, "abc", "pending", true},
		{"missing", 503, 404, "", "", false},
		{"pending", 408, 200, "abc", "pending", true},
		{"confirmed", 504, 200, "abc", "confirmed", true},
		{"unknown", 504, 200, "abc", "unknown", false},
		{"wrongID", 408, 200, "other", "confirmed", false},
		{"lookupFailure", 504, 503, "", "", false},
		{"badRequest", 400, 0, "", "", false},
		{"forbidden", 403, 0, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.RequestURI())
				if r.Method == "POST" {
					w.WriteHeader(tc.post)
					return
				}
				if tc.get == 0 {
					http.Error(w, "unexpected", 500)
					return
				}
				w.WriteHeader(tc.get)
				fmt.Fprintf(w, `{"id":%q,"status":%q}`, tc.id, tc.status)
			}))
			g := Gateway{BaseURL: srv.URL, HTTP: srv.Client()}
			a, err := g.SubmitWithLookup(t.Context(), query.Signed{ID: "abc", Shard: 2, Data: "AA=="})
			srv.Close()
			want := "POST /v1/transactions"
			if tc.get != 0 {
				want += ",GET /v1/transactions/abc?shard=2"
			}
			if strings.Join(calls, ",") != want {
				t.Fatalf("requests %v, want %s", calls, want)
			}
			if tc.recover {
				if err != nil || a.ID != "abc" || a.Status != tc.status {
					t.Fatal(a, err)
				}
			} else {
				var api *httpapi.APIError
				if errors.Is(err, httpapi.ErrSubmissionUnknown) != (tc.get != 0) || !errors.As(err, &api) || api.Status != tc.post || a != (Admission{}) {
					t.Fatal(a, err)
				}
			}
		})
	}
}

func TestWaitRechecksAfterReceiptMoves(t *testing.T) {
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Shard", "1")
		if strings.Contains(r.URL.Path, "/transactions/") {
			reads++
			if reads == 1 {
				w.WriteHeader(503)
				return
			}
			if reads == 2 {
				w.Write([]byte(`{"id":"tx","blockId":"old","status":"confirmed","index":"0"}`))
				return
			}
		}
		w.Write([]byte(`{"id":"tx","blockId":"new","status":"confirmed","index":"0"}`))
	}))
	defer srv.Close()
	g := Gateway{BaseURL: srv.URL, HTTP: srv.Client(), PollInterval: time.Millisecond}
	receipt, err := g.Wait(t.Context(), "tx", 1)
	if err != nil || receipt.BlockID != "new" || reads != 3 {
		t.Fatal(receipt, err, reads)
	}
}

func TestSubmissionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, shard, data string
		ok                bool
	}{
		{"matching", "2", "AQ==", true},
		{"foreign shard", "1", "AQ==", false},
		{"foreign payload", "2", "Ag==", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts, reads := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					posts++
					w.Write([]byte(`{"id":`))
					return
				}
				reads++
				w.Header().Set("X-Shard", tc.shard)
				fmt.Fprintf(w, `{"id":"abc","status":"pending","data":%q}`, tc.data)
			}))
			defer srv.Close()
			g := Gateway{BaseURL: srv.URL, HTTP: srv.Client()}
			_, err := g.SubmitWithLookup(t.Context(), query.Signed{ID: "abc", Shard: 2, Data: "AQ=="})
			if posts != 1 || reads != 1 || (err == nil) != tc.ok || (!tc.ok && !errors.Is(err, httpapi.ErrSubmissionUnknown)) {
				t.Fatal(posts, reads, err)
			}
		})
	}
}
