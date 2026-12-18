package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
)

// view builds a gateway view of a 3-hop transfer 0 -> 1 -> 2 (slots 100,
// 130, 160) whose hops i < len(blocks) are verified in blocks[i]; at is the
// snapshot each shard answered from.
func view(status string, final bool, at string, blocks ...string) TransferStatus {
	v := TransferStatus{Origin: 1, Tx: strings.Repeat("ab", 32), Dst: 3, Amount: assetcap.Units(40), Status: status, Final: final}
	roles := []string{"sent", "forwarded", "credited"}
	for i := range 3 {
		h := TransferHop{Shard: uint64(i + 1), Slot: uint64(100 + 30*i), At: at}
		if i < len(blocks) {
			h.Verified, h.Found, h.Role, h.Block, h.ActualSlot, h.Final = true, true, roles[i], blocks[i], h.Slot, final
		}
		v.Hops = append(v.Hops, h)
	}
	if status == TransferUnknown {
		v.Dst, v.Amount, v.Hops = 0, assetcap.Units(0), v.Hops[:1]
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
		if e.ArrivalRevoked {
			s += "!arrivalRevoked"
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
	want := []string{"included", "arrived", "unknown!revoked!arrivalRevoked", "included", "arrived!recredited", "final"}
	if got := summary(tr); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("history %v, want %v", got, want)
	}
	if tr.Stage != "final" || strings.Join(tr.History[4].Blocks, ",") != "A2,B2,C2" {
		t.Fatalf("%+v", tr)
	}
}

// TestTrackerFirstArrivalAfterRevokedInclusion: the old branch only
// included the transfer and never credited it, so the new branch's arrival
// is a first arrival, not a re-credit: through an unknown view, and when one
// poll jumps from the inclusion straight to the new branch's arrival.
func TestTrackerFirstArrivalAfterRevokedInclusion(t *testing.T) {
	tr := follow(
		view(TransferInFlight, false, "h1", "A"),
		view(TransferUnknown, false, "h2"),
		view(TransferInFlight, false, "h3", "A2"),
		view(TransferCredited, false, "h4", "A2", "B2", "C2"),
	)
	want := "included,unknown!revoked,included,arrived"
	if got := strings.Join(summary(tr), ","); got != want {
		t.Fatalf("history %s, want %s", got, want)
	}
	tr = follow(
		view(TransferInFlight, false, "h1", "A"),
		view(TransferCredited, false, "h2", "A2", "B2", "C2"),
		view(TransferCredited, true, "h3", "A2", "B2", "C2"),
	)
	want = "included,arrived!revoked,final"
	if got := strings.Join(summary(tr), ","); got != want {
		t.Fatalf("history %s, want %s", got, want)
	}
	// A partial route (two verified hops) revoked before arrival is still
	// not an arrival revoked.
	tr = follow(
		view(TransferInFlight, false, "h1", "A", "B"),
		view(TransferInFlight, false, "h2", "A2"),
		view(TransferCredited, false, "h3", "A2", "B2", "C2"),
	)
	want = "included,included!revoked,arrived"
	if got := strings.Join(summary(tr), ","); got != want {
		t.Fatalf("history %s, want %s", got, want)
	}
	for _, e := range tr.History {
		if e.Recredited || e.ArrivalRevoked {
			t.Fatalf("first arrival reported as re-credit: %+v", e)
		}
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
	want := []string{"arrived", "included!revoked!arrivalRevoked", "arrived!recredited"}
	if got := summary(tr); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("history %v, want %v", got, want)
	}
	// Replacing a block directly (no intermediate view) is also a revocation.
	tr = follow(view(TransferCredited, false, "h2", "A", "B", "C"), view(TransferCredited, false, "h3", "A", "B", "C3"))
	// One poll jumps from the old credit to the new block: revoked and
	// re-credited in the same event; the next identical poll adds nothing
	// and the tracker no longer owes a re-arrival.
	tr = follow(
		view(TransferCredited, false, "h2", "A", "B", "C"),
		view(TransferCredited, false, "h3", "A", "B", "C3"),
		view(TransferCredited, false, "h4", "A", "B", "C3"),
		view(TransferCredited, true, "h5", "A", "B", "C3"),
	)
	if got := summary(tr); strings.Join(got, ",") != "arrived,arrived!revoked!arrivalRevoked!recredited,final" {
		t.Fatalf("history %v", got)
	}
	if b := tr.History[1].Blocks; strings.Join(b, ",") != "A,B,C3" {
		t.Fatalf("re-credit blocks %v", b)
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
	tr = follow(view(TransferCredited, false, "h2", "A", "B", "C"), down, conflict)
	if got := summary(tr); strings.Join(got, ",") != "arrived,incomplete,incomplete!revoked!arrivalRevoked" {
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
		{"track", "--origin", "1", "--id", "zz"},
		{"track", "--origin", "1", "--id", id, "--wait", "--until", "credited"},
	} {
		if out, err := runWith(t, stub, dir, "fay", args...); err == nil || out != "" {
			t.Fatalf("%v accepted: %q", args, out)
		}
	}
	if stub.reads != 0 {
		t.Fatal("rejected track commands queried the gateway")
	}
	out, err := runWith(t, stub, dir, "fay", "track", "--origin", "1", "--id", id)
	var tr Tracking
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil || tr.Stage != "included" || !tr.Reached {
		t.Fatalf("single read: %s %v", out, err)
	}
	stub.reads = 0
	out, err = runWith(t, stub, dir, "fay", "track", "--origin", "1", "--id", id, "--wait", "--until", "final", "--observe-timeout", "5s")
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil {
		t.Fatal(out, err)
	}
	want := "included,arrived,included!revoked!arrivalRevoked,arrived!recredited,final"
	if !tr.Reached || tr.Stage != "final" || strings.Join(summary(&tr), ",") != want || tr.Status.Hops[2].Block != "C2" || tr.Status.Hops[2].At != "h5" {
		t.Fatalf("%s", out)
	}
	// Window ends before the stage: the last view, not reached, no error.
	stub.transfers, stub.reads = []TransferStatus{view(TransferInFlight, false, "h1", "A")}, 0
	out, err = runWith(t, stub, dir, "fay", "track", "--origin", "1", "--id", id, "--wait", "--until", "arrived", "--observe-timeout", "50ms")
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil || tr.Reached || tr.Stage != "included" || strings.Contains(out, "credited\"") {
		t.Fatalf("timeout: %s %v", out, err)
	}
	stub.transfers = nil
	if _, err = runWith(t, stub, dir, "fay", "track", "--origin", "1", "--id", id); !errors.Is(err, ErrNoTransferQuery) {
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
	out, err := runWith(t, stub, dir, "gus", "transfer", "--shard", "1", "--dst-shard", "3", "--to", to, "--amount", "40", "--wait", "--observe-timeout", "5s")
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
	if res.Transfer.Origin != 1 || len(res.Transfer.Tx) != 64 {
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

// TestWaitParametersCheckedBeforeSending: a bad --until or tracking budget
// fails before any request, so nothing is signed or broadcast; the same for
// an offline-signed file handed to submit.
func TestWaitParametersCheckedBeforeSending(t *testing.T) {
	f := newFixture(t, 3)
	dir, _ := keystoreWith(t, "hal")
	stub := &gatewayStub{f: f, status: "pending", transfers: []TransferStatus{view(TransferCredited, false, "h", "A", "B", "C")}}
	to := hex.EncodeToString(bytes.Repeat([]byte{7}, 32))
	signedFile := t.TempDir() + "/signed.json"
	platformFile := t.TempDir() + "/platform.json"
	if _, err := runWith(t, stub, dir, "hal", "platform", "--out", platformFile); err != nil {
		t.Fatal(err)
	}
	out, err := runWith(t, stub, dir, "hal", "transfer", "--offline", "--platform", platformFile, "--nonce", "1", "--shard", "1", "--dst-shard", "3", "--to", to, "--amount", "3")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(signedFile, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	hits := stub.hits
	for _, args := range [][]string{
		{"transfer", "--shard", "1", "--dst-shard", "3", "--to", to, "--amount", "3", "--wait", "--until", "credited"},
		{"transfer", "--shard", "1", "--dst-shard", "3", "--to", to, "--amount", "3", "--wait", "--until", ""},
		{"transfer", "--shard", "1", "--dst-shard", "3", "--to", to, "--amount", "3", "--wait", "--observe-timeout", "0s"},
		{"submit", "--file", signedFile, "--wait", "--until", "finall"},
		{"submit", "--file", signedFile, "--wait", "--timeout", "-1s"},
		{"track", "--origin", "1", "--id", strings.Repeat("ab", 32), "--wait", "--until", "done"},
	} {
		if out, err := runWith(t, stub, dir, "hal", args...); err == nil || out != "" {
			t.Fatalf("%v accepted: %q", args, out)
		}
	}
	if stub.hits != hits || len(stub.submitted) != 0 {
		t.Fatalf("bad wait parameters reached the gateway: %d requests, %d submissions", stub.hits-hits, len(stub.submitted))
	}
}

// TestShardFlagsFit64Bits: values above 2^64-1 are refused before they are
// converted (18446744073709551616 must not become shard 0), on every chain flag.
func TestShardFlagsFit64Bits(t *testing.T) {
	f := newFixture(t, 2)
	dir, _ := keystoreWith(t, "ivy")
	stub := &gatewayStub{f: f, status: "pending", transfers: []TransferStatus{view(TransferCredited, true, "h", "A", "B", "C")}}
	id, to := strings.Repeat("ab", 32), hex.EncodeToString(bytes.Repeat([]byte{7}, 32))
	for _, args := range [][]string{
		{"track", "--origin", "18446744073709551616", "--id", id},
		{"track", "--origin", "18446744073709551617", "--id", id, "--wait"},
		{"tx", "--shard", "18446744073709551616", "--id", id},
		{"receipt", "--shard", "18446744073709551616", "--id", id},
		{"balance", "--shard", "18446744073709551616"},
		{"transfer", "--shard", "18446744073709551616", "--to", to, "--amount", "1"},
		{"transfer", "--shard", "1", "--dst-shard", "18446744073709551617", "--to", to, "--amount", "1"},
	} {
		out, err := runWith(t, stub, dir, "ivy", args...)
		if err == nil || out != "" || !strings.Contains(err.Error(), "value out of range") {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
	if stub.hits != 0 {
		t.Fatalf("out-of-range shards reached the gateway (%d requests)", stub.hits)
	}
}

// TestTransferViewMustMatch: a view of another transfer (origin or tx) is an
// error, never this transfer's status or finality.
func TestTransferViewMustMatch(t *testing.T) {
	f := newFixture(t, 3)
	dir, _ := keystoreWith(t, "jon")
	other := view(TransferCredited, true, "h", "A", "B", "C") // origin 1, tx abab…
	stub := &gatewayStub{f: f, foreign: true, transfers: []TransferStatus{other}}
	for _, args := range [][]string{
		{"track", "--origin", "1", "--id", strings.Repeat("cd", 32)}, // other tx
		{"track", "--origin", "2", "--id", strings.Repeat("ab", 32)}, // other origin
	} {
		out, err := runWith(t, stub, dir, "jon", args...)
		if err == nil || out != "" || !strings.Contains(err.Error(), "gateway answered transfer") {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
	// Same tx in another case is the same transfer.
	if out, err := runWith(t, stub, dir, "jon", "track", "--origin", "1", "--id", strings.Repeat("AB", 32)); err != nil || !strings.Contains(out, `"stage": "final"`) {
		t.Fatalf("%q %v", out, err)
	}
}

// TestTrackingBudgetIsSeparate: --timeout covers the source confirmation;
// tracking runs on --observe-timeout, so a route slower than --timeout still
// reaches arrived (default budgets: 2 min and 10 min against 4 hops at K=30).
// The transfer is signed offline first so the short --timeout only has to
// cover submission and confirmation, not key derivation.
func TestTrackingBudgetIsSeparate(t *testing.T) {
	old := trackInterval
	trackInterval = 50 * time.Millisecond
	defer func() { trackInterval = old }()
	f := newFixture(t, 3)
	dir, _ := keystoreWith(t, "kim")
	slow := []TransferStatus{}
	for range 8 {
		slow = append(slow, view(TransferInFlight, false, "h", "A"))
	}
	stub := &gatewayStub{f: f, status: "pending", transfers: append(slow, view(TransferCredited, false, "h", "A", "B", "C"))}
	work := t.TempDir()
	if _, err := runWith(t, stub, dir, "kim", "platform", "--out", work+"/platform.json"); err != nil {
		t.Fatal(err)
	}
	to := hex.EncodeToString(bytes.Repeat([]byte{7}, 32))
	signed, err := runWith(t, stub, dir, "kim", "transfer", "--offline", "--platform", work+"/platform.json", "--nonce", "1", "--shard", "1", "--dst-shard", "3", "--to", to, "--amount", "3")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(work+"/signed.json", []byte(signed), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := runWith(t, stub, dir, "kim", "submit", "--file", work+"/signed.json", "--wait", "--timeout", "250ms", "--observe-timeout", "10s")
	if err != nil {
		t.Fatal(err)
	}
	var res struct{ Transfer *Tracking }
	if err = json.Unmarshal([]byte(out), &res); err != nil || res.Transfer == nil || res.Transfer.Stage != "arrived" || !res.Transfer.Reached {
		t.Fatalf("%s %v", out, err)
	}
	if time.Since(start) < 400*time.Millisecond {
		t.Fatal("tracking did not outlast --timeout; the test proves nothing")
	}
}

func TestUnreadableOriginDoesNotRevokeArrival(t *testing.T) {
	k := tracker{t: &Tracking{}}
	k.observe(time.Time{}, TransferStatus{Status: TransferCredited, Hops: []TransferHop{{Verified: true, Block: "a"}, {Verified: true, Block: "b"}}})
	k.observe(time.Time{}, TransferStatus{Status: TransferIncomplete, Hops: []TransferHop{{Error: "source unavailable"}}})
	if k.t.History[1].Revoked {
		t.Fatal(k.t.History)
	}
}

// adjacent builds the gateway's view of an adjacent transfer 1 -> 2 (the
// shapes cmd/gochainkit-shard's transfer lookup returns): hop i is verified
// in blocks[i] when non-empty; errs and clashes mark read failures and
// contradictions per hop; hops bounds the number of hops answered.
func adjacent(status string, final bool, hops int, blocks, errs, clashes [2]string) TransferStatus {
	v := TransferStatus{Origin: 1, Tx: strings.Repeat("cd", 32), Dst: 2, Amount: assetcap.Units(50), Status: status, Final: final}
	roles := [2]string{"sent", "credited"}
	for i := range hops {
		h := TransferHop{Shard: uint64(i + 1), Slot: uint64(3 + 30*i), Error: errs[i], Conflict: clashes[i]}
		if blocks[i] != "" {
			h.Verified, h.Found, h.Role, h.Block, h.Final = true, true, roles[i], blocks[i], final
		}
		v.Hops = append(v.Hops, h)
	}
	if status == TransferUnknown {
		v.Dst, v.Amount, v.Hops = 0, assetcap.Units(0), nil
	}
	return v
}

// TestTrackerAdjacentRollbackTimeline replays the gateway answers of
// TestAdjacentTransferAcrossRollbacks (cmd/gochainkit-shard): read failures
// never revoke, a replaced source block or a destination on another source
// fork revokes the arrival and never counts as one, and the credit on the
// new branches is a re-credit.
func TestTrackerAdjacentRollbackTimeline(t *testing.T) {
	no := [2]string{}
	tr := follow(
		adjacent(TransferInFlight, false, 2, [2]string{"X"}, no, no),
		adjacent(TransferCredited, false, 2, [2]string{"X", "T"}, no, no),
		adjacent(TransferIncomplete, false, 1, no, [2]string{"source unavailable"}, no),
		adjacent(TransferIncomplete, false, 2, [2]string{"X"}, [2]string{"", "destination unavailable"}, no),
		adjacent(TransferCredited, false, 2, [2]string{"X", "T"}, no, no),
		adjacent(TransferIncomplete, false, 1, no, no, [2]string{"source block changed"}),
		adjacent(TransferUnknown, false, 0, no, no, no),
		adjacent(TransferInFlight, false, 2, [2]string{"Y"}, no, no),
		adjacent(TransferIncomplete, false, 2, [2]string{"Y"}, no, [2]string{"", "destination references another source block"}),
		adjacent(TransferIncomplete, false, 2, [2]string{"Y"}, [2]string{"", "message list unavailable"}, no),
		adjacent(TransferCredited, false, 2, [2]string{"Y", "T2"}, no, no),
		adjacent(TransferCredited, true, 2, [2]string{"Y", "T2"}, no, no),
	)
	want := "included,arrived,incomplete,incomplete,arrived,incomplete!revoked!arrivalRevoked,unknown,included,incomplete,arrived!recredited,final"
	if got := strings.Join(summary(tr), ","); got != want {
		t.Fatalf("history\n %s\nwant\n %s", got, want)
	}
	if tr.Stage != "final" || strings.Join(tr.History[len(tr.History)-2].Blocks, ",") != "Y,T2" {
		t.Fatalf("%+v", tr)
	}
}

func TestCreditNeedsConsistentHops(t *testing.T) {
	for name, change := range map[string]func(*TransferHop){
		"conflict":         func(h *TransferHop) { h.Conflict = "destination references another source block" },
		"unreadable":       func(h *TransferHop) { h.Error = "offline" },
		"unverified":       func(h *TransferHop) { h.Verified = false },
		"notFinal":         func(h *TransferHop) { h.Final = false },
		"missingBlock":     func(h *TransferHop) { h.Block = "" },
		"wrongDestination": func(h *TransferHop) { h.Shard = 9 },
	} {
		t.Run(name, func(t *testing.T) {
			v := adjacent(TransferCredited, true, 2, [2]string{"A", "B"}, [2]string{}, [2]string{})
			change(&v.Hops[1])
			if got := v.Stage(); got != TransferIncomplete {
				t.Fatalf("contradictory credit reported as %s", got)
			}
		})
	}
}

func TestTrackConflictingCreditDoesNotReachFinal(t *testing.T) {
	v := adjacent(TransferCredited, true, 2, [2]string{"A", "B"}, [2]string{}, [2]string{"", "destination references another source block"})
	stub := &gatewayStub{f: newFixture(t, 2), transfers: []TransferStatus{v}}
	dir, _ := keystoreWith(t, "alice")
	out, err := runWith(t, stub, dir, "alice", "track", "--origin", "1", "--id", v.Tx, "--wait", "--until", "final", "--observe-timeout", "100ms")
	var tr Tracking
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil || tr.Reached || tr.Stage != TransferIncomplete || tr.Status.Final || tr.Status.Status != TransferIncomplete || len(tr.Status.Hops) != 2 || tr.Status.Hops[1].Verified || tr.Status.Hops[1].Conflict == "" {
		t.Fatalf("conflicting credit: %s %v", out, err)
	}
}

// TestTrackerFinalSurvivesUnreadableDestination: the demo's read failure
// drill (scripts/shard-wallet-demo.sh read_failure_check). A final adjacent
// transfer whose destination chain is stopped reads as incomplete without a
// revocation; back on the same blocks it is final again and not a re-credit.
// The same outage followed by a credit in another destination block is a
// revoked arrival and a re-credit, which the drill rejects.
func TestTrackerFinalSurvivesUnreadableDestination(t *testing.T) {
	no := [2]string{}
	down := adjacent(TransferIncomplete, false, 2, [2]string{"X"}, [2]string{"", "destination unavailable"}, no)
	down.Hops[0].Final = true
	final := adjacent(TransferCredited, true, 2, [2]string{"X", "T"}, no, no)
	tr := follow(final, down, down, final)
	if got := strings.Join(summary(tr), ","); got != "final,incomplete,final" {
		t.Fatalf("history %s", got)
	}
	if strings.Join(tr.History[2].Blocks, ",") != "X,T" {
		t.Fatalf("blocks after recovery: %+v", tr.History[2])
	}
	moved := adjacent(TransferCredited, true, 2, [2]string{"X", "T2"}, no, no)
	tr = follow(final, down, moved)
	if got := strings.Join(summary(tr), ","); got != "final,incomplete,final!revoked!arrivalRevoked!recredited" {
		t.Fatalf("history %s", got)
	}
}
