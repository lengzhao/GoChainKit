package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
)

func testBlock(s string) string { return fmt.Sprintf("%064x", s) }

func withCheckpoint(h TransferHop) TransferHop {
	if h.Block != "" {
		h.Block = testBlock(h.Block)
		h.Height = h.Slot
		if h.Final {
			h.Finality = &Finality{Shard: h.Shard, Height: h.Height, Block: h.Block, CheckpointHeight: h.Height, Checkpoint: h.Block, Final: true}
		}
	}
	return h
}

// view builds a gateway view of an adjacent transfer 1 -> 3 (slots 100,
// 130) whose hops i < len(blocks) are verified in blocks[i]; at is the
// snapshot each shard answered from.
func view(status string, final bool, at string, blocks ...string) TransferStatus {
	v := TransferStatus{Origin: 1, Tx: strings.Repeat("ab", 32), Dst: 3, Amount: assetcap.Units(40), Status: status, Final: final}
	roles := []string{"sent", "credited"}
	for i, shard := range []uint64{1, 3} {
		h := TransferHop{Shard: shard, Slot: uint64(100 + 30*i), At: at}
		if i < len(blocks) {
			h.Verified, h.Found, h.Role, h.Block, h.ActualSlot, h.Final = true, true, roles[i], blocks[i], h.Slot, final
		}
		v.Hops = append(v.Hops, withCheckpoint(h))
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
		{view(TransferIncomplete, false, "h1", "A"), "incomplete"},
		{view(TransferCredited, false, "h2", "A", "C"), "arrived"},
		{view(TransferCredited, true, "h3", "A", "C"), "final"},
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
		k.observe(time.Unix(int64(i), 0), evaluateTransfer(v))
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
		view(TransferCredited, false, "h2", "A", "C"),
		view(TransferUnknown, false, "h3"),        // A replaced: no send on the new branch yet
		view(TransferInFlight, false, "h4", "A2"), // sent again on the new branch
		view(TransferCredited, false, "h5", "A2", "C2"),
		view(TransferCredited, true, "h6", "A2", "C2"),
	)
	want := []string{"included", "arrived", "unknown!revoked!arrivalRevoked", "included", "arrived!recredited", "final"}
	if got := summary(tr); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("history %v, want %v", got, want)
	}
	if tr.Stage != "final" || strings.Join(tr.History[4].Blocks, ",") != testBlock("A2")+","+testBlock("C2") {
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
		view(TransferCredited, false, "h4", "A2", "C2"),
	)
	want := "included,unknown!revoked,included,arrived"
	if got := strings.Join(summary(tr), ","); got != want {
		t.Fatalf("history %s, want %s", got, want)
	}
	tr = follow(
		view(TransferInFlight, false, "h1", "A"),
		view(TransferCredited, false, "h2", "A2", "C2"),
		view(TransferCredited, true, "h3", "A2", "C2"),
	)
	want = "included,arrived!revoked,final"
	if got := strings.Join(summary(tr), ","); got != want {
		t.Fatalf("history %s, want %s", got, want)
	}
	// A revoked inclusion followed by the new branch's inclusion and
	// arrival is still not an arrival revoked.
	tr = follow(
		view(TransferInFlight, false, "h1", "A"),
		view(TransferInFlight, false, "h2", "A2"),
		view(TransferCredited, false, "h3", "A2", "C2"),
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
		view(TransferCredited, false, "h2", "A", "C"),
		view(TransferInFlight, false, "h3", "A"),
		view(TransferCredited, false, "h4", "A", "C2"),
	)
	want := []string{"arrived", "included!revoked!arrivalRevoked", "arrived!recredited"}
	if got := summary(tr); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("history %v, want %v", got, want)
	}
	// Replacing a block directly (no intermediate view) is also a revocation.
	tr = follow(view(TransferCredited, false, "h2", "A", "C"), view(TransferCredited, false, "h3", "A", "C3"))
	// One poll jumps from the old credit to the new block: revoked and
	// re-credited in the same event; the next identical poll adds nothing
	// and the tracker no longer owes a re-arrival.
	tr = follow(
		view(TransferCredited, false, "h2", "A", "C"),
		view(TransferCredited, false, "h3", "A", "C3"),
		view(TransferCredited, false, "h4", "A", "C3"),
		view(TransferCredited, true, "h5", "A", "C3"),
	)
	if got := summary(tr); strings.Join(got, ",") != "arrived,arrived!revoked!arrivalRevoked!recredited,final" {
		t.Fatalf("history %v", got)
	}
	if b := tr.History[1].Blocks; strings.Join(b, ",") != testBlock("A")+","+testBlock("C3") {
		t.Fatalf("re-credit blocks %v", b)
	}
}

// TestTrackerUnreadableHopIsNotRevocation: a hop that cannot be read makes
// the view incomplete but proves no rollback; a moving snapshot (At) with the
// same processing blocks is no change at all.
func TestTrackerUnreadableHopIsNotRevocation(t *testing.T) {
	down := view(TransferIncomplete, false, "h3", "A")
	down.Hops[1].Error = "shard 3 unreachable"
	tr := follow(
		view(TransferCredited, false, "h2", "A", "C"),
		view(TransferCredited, false, "h2b", "A", "C"), // head moved, same blocks
		down,
		view(TransferCredited, false, "h4", "A", "C"),
	)
	want := []string{"arrived", "incomplete", "arrived"}
	if got := summary(tr); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("history %v, want %v", got, want)
	}
	if tr.Status.Hops[1].At != "h4" || tr.Status.Hops[1].Block != testBlock("C") {
		t.Fatalf("block and snapshot: %+v", tr.Status.Hops[1])
	}
	// A conflicting record (found, not verified, no error) is a revocation.
	conflict := view(TransferIncomplete, false, "h5", "A")
	conflict.Hops[1].Found, conflict.Hops[1].Conflict = true, "processed at slot 131, scheduled 130 (another branch)"
	tr = follow(view(TransferCredited, false, "h2", "A", "C"), down, conflict)
	if got := summary(tr); strings.Join(got, ",") != "arrived,incomplete,incomplete!revoked!arrivalRevoked" {
		t.Fatalf("history %v", got)
	}
}

func TestUnreadableOriginDoesNotRevokeArrival(t *testing.T) {
	k := tracker{t: &Tracking{}}
	k.observe(time.Time{}, evaluateTransfer(view(TransferCredited, false, "h", "a", "b")))
	k.observe(time.Time{}, evaluateTransfer(TransferStatus{Status: TransferIncomplete, Hops: []TransferHop{{Error: "source unavailable"}}}))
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
		v.Hops = append(v.Hops, withCheckpoint(h))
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
	if tr.Stage != "final" || strings.Join(tr.History[len(tr.History)-2].Blocks, ",") != testBlock("Y")+","+testBlock("T2") {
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
		"blankBlock":       func(h *TransferHop) { h.Block = " \t" },
		"actualAtSource":   func(h *TransferHop) { h.ActualSlot = 3 },
		"actualOffSlot":    func(h *TransferHop) { h.ActualSlot = 34 },
		"heightAboveSlot":  func(h *TransferHop) { h.Height = 34 },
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
	if strings.Join(tr.History[2].Blocks, ",") != testBlock("X")+","+testBlock("T") {
		t.Fatalf("blocks after recovery: %+v", tr.History[2])
	}
	moved := adjacent(TransferCredited, true, 2, [2]string{"X", "T2"}, no, no)
	tr = follow(final, down, moved)
	if got := strings.Join(summary(tr), ","); got != "final,incomplete,final!revoked!arrivalRevoked!recredited" {
		t.Fatalf("history %s", got)
	}
}

func TestEvaluationOwnsNormalizedEvidence(t *testing.T) {
	s := view(TransferCredited, true, "head", "a", "b")
	s.Hops[1].ActualSlot++
	result := evaluateTransfer(s)
	if result.stage != TransferIncomplete || result.status.Final || result.status.Hops[1].Verified || !result.status.Hops[0].Verified {
		t.Fatal(result)
	}
	if !s.Hops[1].Verified || !s.Hops[1].Final || !s.Final {
		t.Fatal("mutated input")
	}
	if result.status.Stage() != result.stage {
		t.Fatal("normalized stage changed")
	}
	s.Hops[0].Shard = 3
	if evaluateTransfer(s).status.Hops[0].Verified {
		t.Fatal("retained foreign source")
	}
}

func TestFinalNeedsBothInstalledCheckpoints(t *testing.T) {
	for _, change := range []func(*TransferHop){
		func(h *TransferHop) { h.Finality = nil },
		func(h *TransferHop) { h.Finality.Shard++ },
		func(h *TransferHop) { h.Finality.Block = testBlock("fork") },
		func(h *TransferHop) { h.Finality.CheckpointHeight-- },
	} {
		v := view(TransferCredited, true, "head", "X", "T")
		change(&v.Hops[1])
		got := evaluateTransfer(v)
		if got.stage != "arrived" || got.status.Final || got.status.Hops[1].Final || !got.status.Hops[0].Final {
			t.Fatal(got)
		}
	}
}
