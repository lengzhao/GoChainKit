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

// The gateway tracks 3→1→0→2→6 hop by hop and checks every shard's record
// against the origin's send record and the schedule. It reports a credit
// only when all five hops verify; a stale record of another branch, a
// missing hop, a mismatching field or an unreachable shard leaves the
// observed hops in place and marks the transfer incomplete.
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
	route := []uint32{3, 1, 0, 2, 6}
	roles := []string{"sent", "forwarded", "forwarded", "forwarded", "credited"}
	// records writes the hops of a send at slot from (nil: no record).
	rec := func(i int, from uint64, final bool) accountapi.TransferView {
		next := uint32(0)
		if i+1 < len(route) {
			next = route[i+1]
		}
		slot := from + 30*uint64(i)
		return accountapi.TransferView{At: "snap", Origin: 3, Tx: tx, Found: true, Role: roles[i], Dst: 6, NextHop: next, Slot: slot, Height: slot,
			Amount: 100, Block: strings.Repeat("0", 63) + itoa(i), Final: final}
	}
	put := func(i int, v accountapi.TransferView) { fakes[route[i]].set(path, v) }
	clear := func(i int) { fakes[route[i]].set(path, accountapi.TransferView{At: "snap"}) }
	expect := func(name, status string, verified ...bool) TransferStatus {
		t.Helper()
		st := get()
		if st.Status != status || len(st.Hops) != len(verified) {
			t.Fatalf("%s: status %s with %d hops, want %s: %+v", name, st.Status, len(st.Hops), status, st)
		}
		for i, h := range st.Hops {
			if h.Verified != verified[i] || h.Shard != route[i] {
				t.Fatalf("%s: hop %d %+v", name, i, h)
			}
		}
		return st
	}

	// In flight: the first three hops recorded on schedule.
	for i := range 3 {
		put(i, rec(i, 100, false))
	}
	st := expect("in flight", "in_flight", true, true, true, false, false)
	if st.Dst != 6 || st.Amount != 100 || st.Hops[1].Slot != 130 || st.Hops[1].ActualSlot != 130 || st.Hops[1].Block == "" || st.Hops[1].At != "snap" {
		t.Fatalf("observed hop %+v", st.Hops[1])
	}
	put(3, rec(3, 100, false))
	put(4, rec(4, 100, false))
	if st := expect("credited", "credited", true, true, true, true, true); st.Final {
		t.Fatal("final without final blocks")
	}

	// The origin replaced its block: the send now sits at 101, the other
	// shards still answer from the old branch (130 … 220). Nothing verifies
	// past the origin; the old credit at 220 is not the new path's 221.
	put(0, rec(0, 101, false))
	st = expect("stale branch", "incomplete", true, false, false, false, false)
	if h := st.Hops[4]; h.Slot != 221 || h.ActualSlot != 220 || !strings.Contains(h.Conflict, "another branch") {
		t.Fatalf("stale destination hop %+v", h)
	}
	// Shards 1 and 0 caught up, 2 has not processed it yet, 6 still holds
	// the old credit: a later hop answers while an earlier one is missing.
	put(1, rec(1, 101, false))
	put(2, rec(2, 101, false))
	clear(3)
	st = expect("missing hop", "incomplete", true, true, true, false, false)
	if st.Hops[3].Found || !strings.Contains(st.Hops[4].Conflict, "earlier hop") {
		t.Fatalf("missing hop %+v / %+v", st.Hops[3], st.Hops[4])
	}
	clear(4)
	expect("in flight again", "in_flight", true, true, true, false, false)
	// Recovery: every hop on the new schedule, all final.
	for i := range route {
		put(i, rec(i, 101, true))
	}
	if st := expect("recovered", "credited", true, true, true, true, true); !st.Final || st.Hops[4].ActualSlot != 221 {
		t.Fatalf("recovered %+v", st)
	}

	// A record that disagrees in any field breaks verification.
	for name, bad := range map[string]func(*accountapi.TransferView){
		"amount":   func(v *accountapi.TransferView) { v.Amount = 99 },
		"next hop": func(v *accountapi.TransferView) { v.NextHop = 5 },
		"role":     func(v *accountapi.TransferView) { v.Role = "credited" },
		"dst":      func(v *accountapi.TransferView) { v.Dst = 5 },
		"tx":       func(v *accountapi.TransferView) { v.Tx = strings.Repeat("cd", 32) },
	} {
		v := rec(2, 101, true)
		bad(&v)
		put(2, v)
		if st := expect(name, "incomplete", true, true, false, true, true); st.Final || st.Hops[2].Conflict == "" {
			t.Fatalf("%s: %+v", name, st.Hops[2])
		}
	}
	put(2, rec(2, 101, true))
	// A destination member down: its hop carries the error, the rest stands.
	srv6 := g.shards[6].nodes
	g.shards[6].nodes = []string{dead.URL}
	if st := expect("unreachable", "incomplete", true, true, true, true, false); st.Hops[4].Error == "" || st.Final {
		t.Fatalf("unreachable destination: %+v", st.Hops[4])
	}
	g.shards[6].nodes = srv6
	expect("back", "credited", true, true, true, true, true)
	// A non-final hop keeps the credit from being final.
	put(1, rec(1, 101, false))
	if st := expect("not final", "credited", true, true, true, true, true); st.Final {
		t.Fatal("final with a non-final hop")
	}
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
