package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	accountapi "github.com/lengzhao/GoChainKit/api/http/account"
	"github.com/lengzhao/GoChainKit/shard"
)

// recordShard answers GET /v1/transfers/{origin}/{tx} from its records.
type recordShard struct {
	mu      sync.Mutex
	id      uint32
	records map[string]accountapi.TransferView
}

func (f *recordShard) set(path string, v accountapi.TransferView) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records[path] = v
}

func (f *recordShard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.URL.Path, "/v1/transfers/") {
		w.WriteHeader(404)
		return
	}
	v, ok := f.records[r.URL.Path]
	if !ok {
		v = accountapi.TransferView{At: "head", Found: false}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// The gateway tracks 3→1→0→2→6 hop by hop from each shard's own record:
// unknown before the send, in flight while hops are missing, credited once
// shard 6 credits. An unreachable shard is reported on its hop only.
func TestGatewayTracksTransferHops(t *testing.T) {
	mf := &shard.Manifest{Version: shard.Version, Name: "gw", ShardCount: 7, GenesisTime: 1700000000}
	for s := range uint32(7) {
		mf.Shards = append(mf.Shards, shard.Shard{ID: s, Members: []shard.Member{{ID: "s" + itoa(int(s)), Key: shard.Key{Algorithm: shard.KeyAlgorithm, Bytes: bytes.Repeat([]byte{byte(s + 1)}, 32)}}}})
	}
	mf.Normalize()
	if mf.Delay() != 30 {
		t.Fatalf("default K %d", mf.Delay())
	}
	var fakes []*recordShard
	var endpoints [][]string
	for s := range uint32(7) {
		f := &recordShard{id: s, records: map[string]accountapi.TransferView{}}
		srv := httptest.NewServer(f)
		t.Cleanup(srv.Close)
		fakes = append(fakes, f)
		endpoints = append(endpoints, []string{srv.URL})
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	endpoints[5] = []string{dead.URL} // not on the route
	g, e := NewGateway(mf, endpoints, http.DefaultClient)
	if e != nil {
		t.Fatal(e)
	}
	gw := httptest.NewServer(g.Handler())
	t.Cleanup(gw.Close)
	tx := strings.Repeat("ab", 32)
	path := "/v1/transfers/3/" + tx
	get := func() TransferStatus {
		t.Helper()
		resp, e := http.Get(gw.URL + path)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		var out TransferStatus
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil {
			t.Fatalf("status %d", resp.StatusCode)
		}
		return out
	}
	if st := get(); st.Status != "unknown" || len(st.Hops) != 1 || st.Hops[0].Shard != 3 || st.Hops[0].Found {
		t.Fatalf("before the send: %+v", st)
	}
	rec := func(role string, next uint32, slot uint64) accountapi.TransferView {
		return accountapi.TransferView{At: "h", Origin: 3, Tx: tx, Found: true, Role: role, Dst: 6, NextHop: next, Slot: slot, Amount: 100}
	}
	fakes[3].set(path, rec("sent", 1, 100))
	fakes[1].set(path, rec("forwarded", 0, 130))
	fakes[0].set(path, rec("forwarded", 2, 160))
	st := get()
	if st.Status != "in_flight" || st.Dst != 6 || st.Amount != 100 || len(st.Hops) != 5 {
		t.Fatalf("in flight: %+v", st)
	}
	wantShard := []uint32{3, 1, 0, 2, 6}
	wantSlot := []uint64{100, 130, 160, 190, 220}
	for i, h := range st.Hops {
		if h.Shard != wantShard[i] || h.Slot != wantSlot[i] || h.Found != (i < 3) || h.Error != "" {
			t.Fatalf("hop %d: %+v", i, h)
		}
	}
	fakes[2].set(path, rec("forwarded", 6, 190))
	fakes[6].set(path, rec("credited", 0, 220))
	if st := get(); st.Status != "credited" || !st.Hops[4].Found || st.Hops[4].Role != "credited" {
		t.Fatalf("credited: %+v", st)
	}
	// A destination member down: the hop carries the error, the rest stands.
	srv6 := endpoints[6]
	g.shards[6].nodes = []string{dead.URL}
	if st := get(); st.Status != "in_flight" || st.Hops[4].Error == "" || !st.Hops[3].Found {
		t.Fatalf("unreachable destination: %+v", st)
	}
	g.shards[6].nodes = srv6
	for _, bad := range []string{"/v1/transfers/9/" + tx, "/v1/transfers/3/xyz"} {
		resp, e := http.Get(gw.URL + bad)
		if e != nil {
			t.Fatal(e)
		}
		resp.Body.Close()
		if resp.StatusCode < 400 || resp.StatusCode >= 500 {
			t.Fatalf("%s answered %d", bad, resp.StatusCode)
		}
	}
}
