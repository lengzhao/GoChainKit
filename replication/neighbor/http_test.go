package neighbor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storagecap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

func openBolt(t *testing.T) storagecap.Database {
	t.Helper()
	b, e := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "neighbor.db")})
	if e != nil {
		t.Fatal(e)
	}
	db, e := b.Open(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestHTTPRepresentation(t *testing.T) {
	f := newFixture(1)
	handler := Handler(Static(map[uint64]Serving{nbr: f.a}), 2)
	for _, accept := range []string{"", "application/json", "application/cbor"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/shards/1/heights/1", nil)
		req.Header.Set("Accept", accept)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		want := "application/json"
		if accept == "application/cbor" {
			want = accept
		}
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != want || w.Header().Get("Vary") != "Accept" || json.Valid(w.Body.Bytes()) != (want == "application/json") {
			t.Fatalf("Accept %q: status %d headers %v", accept, w.Code, w.Header())
		}
	}
}

func TestHTTPRoundTrip(t *testing.T) {
	f := newFixture(4)
	srv := httptest.NewServer(Handler(Static(map[uint64]Serving{nbr: f.a}), 2))
	defer srv.Close()
	c, e := NewClient(srv.URL, srv.Client())
	if e != nil {
		t.Fatal(e)
	}
	s := f.sync(t, nil, c)
	ctx := context.Background()
	for slot := uint64(3); slot <= 7; slot++ {
		in, e := s.Inputs(ctx, slot)
		if e != nil || in[0].Block != f.a.canon[slot-3] {
			t.Fatalf("slot %d over HTTP: %+v %v", slot, in, e)
		}
	}
	if in, _ := s.Inputs(ctx, 4); len(in[0].Items) != 3 {
		t.Fatalf("paged list: %+v", in)
	}
	if _, e := s.Inputs(ctx, 8); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("beyond head: %v", e)
	}
	for path, code := range map[string]int{
		"/v1/shards/1/heights/99":                                           200, // no ids, head only
		"/v1/shards/9/heights/1":                                            404,
		"/v1/shards/1/heights/x":                                            400,
		"/v1/shards/1/blocks/zz":                                            400,
		fmt.Sprintf("/v1/shards/1/blocks/%x/outbox/7", f.a.canon[1]):        404,
		fmt.Sprintf("/v1/shards/1/blocks/%x/outbox/2?page=5", f.a.canon[1]): 404,
	} {
		resp, e := http.Get(srv.URL + path)
		if e != nil {
			t.Fatal(e)
		}
		resp.Body.Close()
		if resp.StatusCode != code {
			t.Fatalf("%s: %d, want %d", path, resp.StatusCode, code)
		}
	}
	if _, e := NewClient("ftp://x", nil); e == nil {
		t.Fatal("bad base accepted")
	}
}

func TestHTTPServerDownIsUnavailable(t *testing.T) {
	f := newFixture(4)
	srv := httptest.NewServer(Handler(Static(map[uint64]Serving{nbr: f.a}), 2))
	c, _ := NewClient(srv.URL, srv.Client())
	srv.Close()
	s := f.sync(t, nil, c)
	s.c.Timeout = 200 * time.Millisecond
	if _, e := s.Inputs(context.Background(), 4); e == nil || !strings.Contains(e.Error(), ErrUnavailable.Error()) {
		t.Fatalf("closed server: %v", e)
	}
}

// Example shows the read-only D10 interface served for shard 0: discovery by
// height, block by hash and the paged list toward shard 1.
func ExampleHandler() {
	f := newFixture(1)
	srv := httptest.NewServer(Handler(Static(map[uint64]Serving{nbr: f.a}), 2))
	defer srv.Close()
	get := func(path string) map[string]any {
		resp, e := http.Get(srv.URL + path)
		if e != nil {
			panic(e)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var v map[string]any
		_ = json.Unmarshal(b, &v)
		return v
	}
	h := get("/v1/shards/1/heights/1")
	fmt.Println("height", h["height"], "headHeight", h["headHeight"], "candidates", len(h["ids"].([]any)))
	b := get(fmt.Sprintf("/v1/shards/1/blocks/%x", f.a.canon[1]))
	fmt.Println("block shard", b["shard"], "hash matches", b["hash"] == fmt.Sprintf("%x", f.a.canon[1]))
	for page := 0; page < 2; page++ {
		p := get(fmt.Sprintf("/v1/shards/1/blocks/%x/outbox/2?page=%d", f.a.canon[1], page))
		fmt.Println("page", p["index"], "of", p["pages"], "count", p["count"], "items", len(p["items"].([]any)))
	}
	e := get(fmt.Sprintf("/v1/shards/1/blocks/%x/outbox/2", f.a.canon[0]))
	fmt.Println("genesis toward 2: pages", e["pages"], "count", e["count"], "items", e["items"])
	above := get("/v1/shards/1/heights/7")
	fmt.Println("above head: ids", above["ids"], "headHeight", above["headHeight"])
	// Output:
	// height 1 headHeight 1 candidates 1
	// block shard 1 hash matches true
	// page 0 of 2 count 3 items 2
	// page 1 of 2 count 3 items 1
	// genesis toward 2: pages 1 count 0 items []
	// above head: ids [] headHeight 1
}
