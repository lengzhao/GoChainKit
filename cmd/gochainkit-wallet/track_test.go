package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/client/gateway"
)

// view builds a gateway view of an adjacent transfer 1 -> 3 (slots 100,
// 130) whose hops i < len(blocks) are verified in blocks[i]; at is the
// snapshot each shard answered from.
func view(status string, final bool, at string, blocks ...string) gateway.TransferStatus {
	v := gateway.TransferStatus{Origin: 1, Tx: strings.Repeat("ab", 32), Dst: 3, Amount: assetcap.Units(40), Status: status, Final: final}
	roles := []string{"sent", "credited"}
	for i, shard := range []uint64{1, 3} {
		h := gateway.TransferHop{Shard: shard, Slot: uint64(100 + 30*i), At: at}
		if i < len(blocks) {
			h.Verified, h.Found, h.Role, h.Block, h.ActualSlot, h.Final = true, true, roles[i], blocks[i], h.Slot, final
		}
		if h.Block != "" {
			h.Block = fmt.Sprintf("%064x", h.Block)
			h.Height = h.Slot
			if final {
				h.Finality = &gateway.Finality{Shard: h.Shard, Height: h.Height, Block: h.Block, CheckpointHeight: h.Height, Checkpoint: h.Block, Final: true}
			}
		}
		v.Hops = append(v.Hops, h)
	}
	if status == gateway.TransferUnknown {
		v.Dst, v.Amount, v.Hops = 0, assetcap.Units(0), v.Hops[:1]
	}
	return v
}

func summary(t *gateway.Tracking) []string {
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
	stub := &gatewayStub{f: f, transfers: []gateway.TransferStatus{
		view(gateway.TransferInFlight, false, "h1", "A"),
		view(gateway.TransferCredited, false, "h2", "A", "C"),
		view(gateway.TransferInFlight, false, "h3", "A"),
		view(gateway.TransferCredited, false, "h4", "A", "C2"),
		view(gateway.TransferCredited, true, "h5", "A", "C2"),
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
	var tr gateway.Tracking
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil || tr.Stage != "included" || !tr.Reached {
		t.Fatalf("single read: %s %v", out, err)
	}
	stub.reads = 0
	out, err = runWith(t, stub, dir, "fay", "track", "--origin", "1", "--id", id, "--wait", "--until", "final", "--observe-timeout", "5s")
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil {
		t.Fatal(out, err)
	}
	want := "included,arrived,included!revoked!arrivalRevoked,arrived!recredited,final"
	if !tr.Reached || tr.Stage != "final" || strings.Join(summary(&tr), ",") != want || tr.Status.Hops[1].Block != fmt.Sprintf("%064x", "C2") || tr.Status.Hops[1].At != "h5" {
		t.Fatalf("%s", out)
	}
	// Window ends before the stage: the last view, not reached, no error.
	stub.transfers, stub.reads = []gateway.TransferStatus{view(gateway.TransferInFlight, false, "h1", "A")}, 0
	out, err = runWith(t, stub, dir, "fay", "track", "--origin", "1", "--id", id, "--wait", "--until", "arrived", "--observe-timeout", "50ms")
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil || tr.Reached || tr.Stage != "included" || strings.Contains(out, "credited\"") {
		t.Fatalf("timeout: %s %v", out, err)
	}
	stub.transfers = nil
	if _, err = runWith(t, stub, dir, "fay", "track", "--origin", "1", "--id", id); !errors.Is(err, gateway.ErrNoTransferQuery) {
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
	stub := &gatewayStub{f: f, status: "pending", transfers: []gateway.TransferStatus{
		view(gateway.TransferInFlight, false, "h1", "A"),
		view(gateway.TransferCredited, false, "h2", "A", "C"),
	}}
	to := hex.EncodeToString(bytes.Repeat([]byte{8}, 32))
	out, err := runWith(t, stub, dir, "gus", "transfer", "--shard", "1", "--dst-shard", "3", "--to", to, "--amount", "40", "--wait", "--observe-timeout", "5s")
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Transfer    *gateway.Tracking
		Destination *gateway.DestinationObservation
	}
	if err = json.Unmarshal([]byte(out), &res); err != nil || res.Transfer == nil || res.Destination != nil || res.Transfer.Stage != "arrived" || !res.Transfer.Reached {
		t.Fatalf("%s %v", out, err)
	}
	if res.Transfer.Origin != 1 || len(res.Transfer.Tx) != 64 {
		t.Fatalf("tracked %d/%s", res.Transfer.Origin, res.Transfer.Tx)
	}
	// A JSON 404 is an answer of an S6 gateway, not a missing route.
	g := &gateway.Gateway{BaseURL: "", HTTP: http.DefaultClient}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(404)
		w.Write([]byte(`{"error":{"code":"unknown_shard"}}`))
	}))
	defer srv.Close()
	g.BaseURL = srv.URL
	if _, err = g.Transfer(context.Background(), 9, strings.Repeat("ab", 32)); err == nil || errors.Is(err, gateway.ErrNoTransferQuery) {
		t.Fatal("JSON 404 treated as a missing endpoint:", err)
	}
}

// TestWaitParametersCheckedBeforeSending: a bad --until or tracking budget
// fails before any request, so nothing is signed or broadcast; the same for
// an offline-signed file handed to submit.
func TestWaitParametersCheckedBeforeSending(t *testing.T) {
	f := newFixture(t, 3)
	dir, _ := keystoreWith(t, "hal")
	stub := &gatewayStub{f: f, status: "pending", transfers: []gateway.TransferStatus{view(gateway.TransferCredited, false, "h", "A", "C")}}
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
	stub := &gatewayStub{f: f, status: "pending", transfers: []gateway.TransferStatus{view(gateway.TransferCredited, true, "h", "A", "C")}}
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
	other := view(gateway.TransferCredited, true, "h", "A", "C") // origin 1, tx abab…
	stub := &gatewayStub{f: f, foreign: true, transfers: []gateway.TransferStatus{other}}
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
	slow := []gateway.TransferStatus{}
	for range 8 {
		slow = append(slow, view(gateway.TransferInFlight, false, "h", "A"))
	}
	stub := &gatewayStub{f: f, status: "pending", transfers: append(slow, view(gateway.TransferCredited, false, "h", "A", "C"))}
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
	var res struct{ Transfer *gateway.Tracking }
	if err = json.Unmarshal([]byte(out), &res); err != nil || res.Transfer == nil || res.Transfer.Stage != "arrived" || !res.Transfer.Reached {
		t.Fatalf("%s %v", out, err)
	}
	if time.Since(start) < 400*time.Millisecond {
		t.Fatal("tracking did not outlast --timeout; the test proves nothing")
	}
}

// adjacent builds the gateway's view of an adjacent transfer 1 -> 2 (the
// shapes cmd/gochainkit-shard's transfer lookup returns): hop i is verified
// in blocks[i] when non-empty; errs and clashes mark read failures and
// contradictions per hop; hops bounds the number of hops answered.
func adjacent(status string, final bool, hops int, blocks, errs, clashes [2]string) gateway.TransferStatus {
	v := gateway.TransferStatus{Origin: 1, Tx: strings.Repeat("cd", 32), Dst: 2, Amount: assetcap.Units(50), Status: status, Final: final}
	roles := [2]string{"sent", "credited"}
	for i := range hops {
		h := gateway.TransferHop{Shard: uint64(i + 1), Slot: uint64(3 + 30*i), Error: errs[i], Conflict: clashes[i]}
		if blocks[i] != "" {
			h.Verified, h.Found, h.Role, h.Block, h.Final = true, true, roles[i], blocks[i], final
		}
		if h.Block != "" {
			h.Block = fmt.Sprintf("%064x", h.Block)
			h.Height = h.Slot
			if final {
				h.Finality = &gateway.Finality{Shard: h.Shard, Height: h.Height, Block: h.Block, CheckpointHeight: h.Height, Checkpoint: h.Block, Final: true}
			}
		}
		v.Hops = append(v.Hops, h)
	}
	if status == gateway.TransferUnknown {
		v.Dst, v.Amount, v.Hops = 0, assetcap.Units(0), nil
	}
	return v
}

func TestTrackConflictingCreditDoesNotReachFinal(t *testing.T) {
	v := adjacent(gateway.TransferCredited, true, 2, [2]string{"A", "B"}, [2]string{}, [2]string{"", "destination references another source block"})
	stub := &gatewayStub{f: newFixture(t, 2), transfers: []gateway.TransferStatus{v}}
	dir, _ := keystoreWith(t, "alice")
	out, err := runWith(t, stub, dir, "alice", "track", "--origin", "1", "--id", v.Tx, "--wait", "--until", "final", "--observe-timeout", "100ms")
	var tr gateway.Tracking
	if err != nil || json.Unmarshal([]byte(out), &tr) != nil || tr.Reached || tr.Stage != gateway.TransferIncomplete || tr.Status.Final || tr.Status.Status != gateway.TransferIncomplete || len(tr.Status.Hops) != 2 || tr.Status.Hops[1].Verified || tr.Status.Hops[1].Conflict == "" {
		t.Fatalf("conflicting credit: %s %v", out, err)
	}
}

// TestTrackRejectsInconsistentAdjacentCredit: a credited view must show the
// source hop sent and the target hop credited at a strictly later slot
// (K > 0) and, when its processing slot is given, exactly at its schedule
// with a height not above it; the route is one hop between direct
// neighbours with a nonzero amount and non-blank blocks; only known
// statuses count. None of these views may reach
// arrived or final, or keep a final flag; the untouched view reaches both.
func TestTrackRejectsInconsistentAdjacentCredit(t *testing.T) {
	base := func() gateway.TransferStatus {
		return adjacent(gateway.TransferCredited, true, 2, [2]string{"A", "B"}, [2]string{}, [2]string{})
	}
	variants := map[string]func(until string) gateway.TransferStatus{
		"target slot equals source": func(string) gateway.TransferStatus { v := base(); v.Hops[1].Slot = 3; return v },
		"target slot before source": func(string) gateway.TransferStatus { v := base(); v.Hops[1].Slot = 2; return v },
		"target role sent":          func(string) gateway.TransferStatus { v := base(); v.Hops[1].Role = "sent"; return v },
		// Source ActualSlot omitted, target scheduled at 33 but processed
		// at or before the source slot, or off its scheduled slot.
		"target actual slot before source": func(string) gateway.TransferStatus { v := base(); v.Hops[1].ActualSlot = 2; return v },
		"target actual slot equals source": func(string) gateway.TransferStatus { v := base(); v.Hops[1].ActualSlot = 3; return v },
		"target actual slot after schedule": func(string) gateway.TransferStatus {
			v := base()
			v.Hops[1].ActualSlot = 34
			return v
		},
		"target height above its slot": func(string) gateway.TransferStatus {
			v := base()
			v.Hops[0].Height, v.Hops[0].ActualSlot = 3, 3
			v.Hops[1].Height, v.Hops[1].ActualSlot = 34, 33
			return v
		},
		"same shard":         func(string) gateway.TransferStatus { v := base(); v.Dst, v.Hops[1].Shard = 1, 1; return v },
		"non-adjacent shard": func(string) gateway.TransferStatus { v := base(); v.Dst, v.Hops[1].Shard = 4, 4; return v },
		"extra forwarded hop": func(string) gateway.TransferStatus {
			v := base()
			mid := v.Hops[0]
			mid.Shard, mid.Role, mid.Slot, mid.Block = 3, "forwarded", 33, "C"
			v.Hops[1].Slot = 63
			v.Hops = []gateway.TransferHop{v.Hops[0], mid, v.Hops[1]}
			return v
		},
		"zero amount":        func(string) gateway.TransferStatus { v := base(); v.Amount = assetcap.Units(0); return v },
		"blank target block": func(string) gateway.TransferStatus { v := base(); v.Hops[1].Block = "   "; return v },
		"incomplete conflict keeps success flags": func(string) gateway.TransferStatus {
			v := base()
			v.Status, v.Hops[1].Conflict = gateway.TransferIncomplete, "mismatch"
			return v
		},
		"status is the waited stage": func(until string) gateway.TransferStatus {
			v := base()
			v.Status, v.Final, v.Hops = until, false, nil
			return v
		},
	}
	dir, _ := keystoreWith(t, "alice")
	f := newFixture(t, 2)
	track := func(v gateway.TransferStatus, until string) (gateway.Tracking, string, error) {
		stub := &gatewayStub{f: f, transfers: []gateway.TransferStatus{v}}
		out, err := runWith(t, stub, dir, "alice", "track", "--origin", "1", "--id", v.Tx, "--wait", "--until", until, "--observe-timeout", "100ms")
		var tr gateway.Tracking
		if err == nil {
			err = json.Unmarshal([]byte(out), &tr)
		}
		return tr, out, err
	}
	for name, mutate := range variants {
		for _, until := range []string{"arrived", "final"} {
			tr, out, err := track(mutate(until), until)
			if err != nil || tr.Reached || tr.Stage != gateway.TransferIncomplete || tr.Status.Status != gateway.TransferIncomplete || tr.Status.Final {
				t.Fatalf("%s --until %s: %s %v", name, until, out, err)
			}
			for i, h := range tr.Status.Hops {
				if i > 0 && (h.Verified || h.Final) {
					t.Fatalf("%s --until %s kept the target hop: %s", name, until, out)
				}
			}
			// The source's own evidence is not contradicted and stays.
			if len(tr.Status.Hops) > 0 && (!tr.Status.Hops[0].Verified || !tr.Status.Hops[0].Final) {
				t.Fatalf("%s --until %s dropped the source hop: %s", name, until, out)
			}
		}
	}
	for _, until := range []string{"arrived", "final"} {
		tr, out, err := track(base(), until)
		if err != nil || !tr.Reached || tr.Stage != "final" || !tr.Status.Final {
			t.Fatalf("consistent credit --until %s: %s %v", until, out, err)
		}
	}
	// A credit with only the source hop never had a target to verify.
	v := base()
	v.Hops = v.Hops[:1]
	if s := v.Stage(); s != gateway.TransferIncomplete {
		t.Fatalf("one-hop credit: %s", s)
	}
}

func TestFinalityCommand(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/shards/2/chain/finality/15" {
			t.Error(r.URL)
		}
		w.Header().Set("X-Shard", "2")
		json.NewEncoder(w).Encode(gateway.Finality{Shard: 2, Height: 15, Block: hash, CheckpointHeight: 15, Checkpoint: hash, Final: true})
	}))
	defer srv.Close()
	var out bytes.Buffer
	err := runAccount([]string{"finality", "--api", srv.URL, "--shard", "2", "--height", "15"}, &out, strings.NewReader(""))
	var f gateway.Finality
	if err != nil || json.Unmarshal(out.Bytes(), &f) != nil || !f.Final || !f.Matches(2, 15, hash) {
		t.Fatal(err, out.String())
	}
}
