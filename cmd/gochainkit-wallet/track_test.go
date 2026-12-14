package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// view builds a gateway view of a 3-hop transfer 0 -> 1 -> 2 (slots 100,
// 130, 160) whose hops i < len(blocks) are verified in blocks[i]; at is the
// snapshot each shard answered from.
func view(status string, final bool, at string, blocks ...string) TransferStatus {
	v := TransferStatus{Origin: 0, Tx: strings.Repeat("ab", 32), Dst: 2, Amount: 40, Status: status, Final: final}
	roles := []string{"sent", "forwarded", "credited"}
	for i := range 3 {
		h := TransferHop{Shard: uint32(i), Slot: uint64(100 + 30*i), At: at}
		if i < len(blocks) {
			h.Verified, h.Found, h.Role, h.Block, h.ActualSlot, h.Final = true, true, roles[i], blocks[i], h.Slot, final
		}
		v.Hops = append(v.Hops, h)
	}
	if status == TransferUnknown {
		v.Dst, v.Amount, v.Hops = 0, 0, v.Hops[:1]
	}
	return v
}

func TestStages(t *testing.T) {
	for _, c := range []struct {
		v    TransferStatus
		want string
	}{
		{view(TransferUnknown, false, "h0"), "unknown"},
		{view(TransferInFlight, false, "h1"), "in_flight"}, // nothing verified yet
		{view(TransferInFlight, false, "h1", "A"), "included"},
		{view(TransferInFlight, false, "h1", "A", "B"), "included"},
		{view(TransferIncomplete, false, "h1", "A"), "incomplete"},
		{view(TransferCredited, false, "h2", "A", "B", "C"), "arrived"},
		{view(TransferCredited, true, "h3", "A", "B", "C"), "final"},
	} {
		if got := c.v.Stage(); got != c.want {
			t.Fatalf("%s final=%v blocks=%v: stage %s, want %s", c.v.Status, c.v.Final, c.v.blocks(), got, c.want)
		}
	}
}

func follow(views ...TransferStatus) *Tracking {
	t := &Tracking{}
	k := &tracker{t: t}
	for i, v := range views {
		k.observe(time.Unix(int64(i), 0), v)
	}
	return t
}

func summary(t *Tracking) []string {
	var out []string
	for _, e := range t.History {
		s := e.Stage
		if e.Revoked {
			s += "!revoked"
		}
		if e.Recredited {
			s += "!recredited"
		}
		out = append(out, s)
	}
	return out
}

// TestTrackerOriginRollback: the source block is replaced after the transfer
// arrived. The wallet reports the revocation, the inclusion on the new
// branch, the new arrival (replayed state) with the new blocks, then final.
func TestTrackerOriginRollback(t *testing.T) {
	tr := follow(
		view(TransferInFlight, false, "h1", "A"),
		view(TransferCredited, false, "h2", "A", "B", "C"),
		view(TransferUnknown, false, "h3"),        // A replaced: no send on the new branch yet
		view(TransferInFlight, false, "h4", "A2"), // sent again on the new branch
		view(TransferCredited, false, "h5", "A2", "B2", "C2"),
		view(TransferCredited, true, "h6", "A2", "B2", "C2"),
	)
	want := []string{"included", "arrived", "unknown!revoked", "included", "arrived!recredited", "final"}
	if got := summary(tr); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("history %v, want %v", got, want)
	}
	if tr.Stage != "final" || strings.Join(tr.History[4].Blocks, ",") != "A2,B2,C2" {
		t.Fatalf("%+v", tr)
	}
}

// TestTrackerDestinationRollback: only the destination block is replaced;
// the credit moves from C to C2.
func TestTrackerDestinationRollback(t *testing.T) {
	tr := follow(
		view(TransferCredited, false, "h2", "A", "B", "C"),
		view(TransferInFlight, false, "h3", "A", "B"),
		view(TransferCredited, false, "h4", "A", "B", "C2"),
	)
	want := []string{"arrived", "included!revoked", "arrived!recredited"}
	if got := summary(tr); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("history %v, want %v", got, want)
	}
	// Replacing a block directly (no intermediate view) is also a revocation.
	tr = follow(view(TransferCredited, false, "h2", "A", "B", "C"), view(TransferCredited, false, "h3", "A", "B", "C3"))
	if got := summary(tr); strings.Join(got, ",") != "arrived,arrived!revoked" {
		t.Fatalf("history %v", got)
	}
}

// TestTrackerUnreadableHopIsNotRevocation: a hop that cannot be read makes
// the view incomplete but proves no rollback; a moving snapshot (At) with the
// same processing blocks is no change at all.
func TestTrackerUnreadableHopIsNotRevocation(t *testing.T) {
	down := view(TransferIncomplete, false, "h3", "A", "B")
	down.Hops[2].Error = "shard 2 unreachable"
	tr := follow(
		view(TransferCredited, false, "h2", "A", "B", "C"),
		view(TransferCredited, false, "h2b", "A", "B", "C"), // head moved, same blocks
		down,
		view(TransferCredited, false, "h4", "A", "B", "C"),
	)
	want := []string{"arrived", "incomplete", "arrived"}
	if got := summary(tr); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("history %v, want %v", got, want)
	}
	if tr.Status.Hops[2].At != "h4" || tr.Status.Hops[2].Block != "C" {
		t.Fatalf("block and snapshot: %+v", tr.Status.Hops[2])
	}
	// A conflicting record (found, not verified, no error) is a revocation.
	conflict := view(TransferIncomplete, false, "h5", "A", "B")
	conflict.Hops[2].Found, conflict.Hops[2].Conflict = true, "processed at slot 161, scheduled 160 (another branch)"
	tr = follow(view(TransferCredited, false, "h2", "A", "B", "C"), conflict)
	if got := summary(tr); strings.Join(got, ",") != "arrived,incomplete!revoked" {
		t.Fatalf("history %v", got)
	}
}

func runWith(t *testing.T, stub *gatewayStub, dir, key string, args ...string) (string, error) {
	t.Helper()
	srv := httptest.NewServer(stub)
	defer srv.Close()
	var out bytes.Buffer
	err := runAccount(append(args, "--api", srv.URL, "--keystore", dir, "--key", key), &out, strings.NewReader(""))
	return out.String(), err
}

// TestTrackCommand: track needs --origin (explicit 0 allowed, negatives
// refused before any request) and a transaction ID; --wait --until final
// follows the transfer through a rollback; a pre-S6 gateway is reported.
func TestTrackCommand(t *testing.T) {
	old := trackInterval
	trackInterval = 5 * time.Millisecond
	defer func() { trackInterval = old }()
	f := newFixture(t, 3)
	dir, _ := keystoreWith(t, "fay")
	id := strings.Repeat("ab", 32)
	stub := &gatewayStub{f: f, transfers: []TransferStatus{
		view(TransferInFlight, false, "h1", "A"),
		view(TransferCredited, false, "h2", "A", "B", "C"),
		view(TransferInFlight, false, "h3", "A", "B"),
		view(TransferCredited, false, "h4", "A", "B", "C2"),
		view(TransferCredited, true, "h5", "A", "B", "C2"),
	}}
	for _, args := range [][]string{
		{"track", "--id", id},
		{"track", "--origin", "-1", "--id", id},
		{"track", "--origin", "0", "--id", "zz"},
		{"track", "--origin", "0", "--id", id, "--wait", "--until", "credited"},
	} {
		if out, err := runWith(t, stub, dir, "fay", args...); err == nil || out != "" {
			t.Fatalf("%v accepted: %q", args, out)
		}
	}
	if stub.reads != 0 {
		t.Fatal("rejected track commands queried the gateway")
	}
	out, err := runWith(t, stub, dir, "fay", "track", "--origin", "0", "--id", id)
	var tr Tracking
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil || tr.Stage != "included" || !tr.Reached {
		t.Fatalf("single read: %s %v", out, err)
	}
	stub.reads = 0
	out, err = runWith(t, stub, dir, "fay", "track", "--origin", "0", "--id", id, "--wait", "--until", "final", "--observe-timeout", "5s")
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil {
		t.Fatal(out, err)
	}
	want := "included,arrived,included!revoked,arrived!recredited,final"
	if !tr.Reached || tr.Stage != "final" || strings.Join(summary(&tr), ",") != want || tr.Status.Hops[2].Block != "C2" || tr.Status.Hops[2].At != "h5" {
		t.Fatalf("%s", out)
	}
	// Window ends before the stage: the last view, not reached, no error.
	stub.transfers, stub.reads = []TransferStatus{view(TransferInFlight, false, "h1", "A")}, 0
	out, err = runWith(t, stub, dir, "fay", "track", "--origin", "0", "--id", id, "--wait", "--until", "arrived", "--observe-timeout", "50ms")
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil || tr.Reached || tr.Stage != "included" || strings.Contains(out, "credited\"") {
		t.Fatalf("timeout: %s %v", out, err)
	}
	stub.transfers = nil
	if _, err = runWith(t, stub, dir, "fay", "track", "--origin", "0", "--id", id); !errors.Is(err, ErrNoTransferQuery) {
		t.Fatal("pre-S6 gateway:", err)
	}
}

// TestCrossShardWaitTracksByID: on an S6 gateway, transfer --wait follows
// the transfer by origin and transaction ID (no balance observation); on a
// gateway answering a JSON 404 (e.g. unknown shard) it fails instead of
// silently falling back.
func TestCrossShardWaitTracksByID(t *testing.T) {
	old := trackInterval
	trackInterval = 5 * time.Millisecond
	defer func() { trackInterval = old }()
	f := newFixture(t, 3)
	dir, _ := keystoreWith(t, "gus")
	stub := &gatewayStub{f: f, status: "pending", transfers: []TransferStatus{
		view(TransferInFlight, false, "h1", "A"),
		view(TransferCredited, false, "h2", "A", "B", "C"),
	}}
	to := hex.EncodeToString(bytes.Repeat([]byte{8}, 32))
	out, err := runWith(t, stub, dir, "gus", "transfer", "--shard", "0", "--dst-shard", "2", "--to", to, "--amount", "40", "--wait", "--observe-timeout", "5s")
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Transfer    *Tracking
		Destination *DestinationObservation
	}
	if err = json.Unmarshal([]byte(out), &res); err != nil || res.Transfer == nil || res.Destination != nil || res.Transfer.Stage != "arrived" || !res.Transfer.Reached {
		t.Fatalf("%s %v", out, err)
	}
	if res.Transfer.Origin != 0 || len(res.Transfer.Tx) != 64 {
		t.Fatalf("tracked %d/%s", res.Transfer.Origin, res.Transfer.Tx)
	}
	// A JSON 404 is an answer of an S6 gateway, not a missing route.
	g := &Gateway{base: "", http: http.DefaultClient}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(404)
		w.Write([]byte(`{"error":{"code":"unknown_shard"}}`))
	}))
	defer srv.Close()
	g.base = srv.URL
	if _, err = g.Transfer(context.Background(), 9, strings.Repeat("ab", 32)); err == nil || errors.Is(err, ErrNoTransferQuery) {
		t.Fatal("JSON 404 treated as a missing endpoint:", err)
	}
}
