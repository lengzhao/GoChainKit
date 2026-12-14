package main

// Cross-shard transfer tracking (S6, cross-shard.md D12). The gateway's
// GET /v1/transfers/{origin}/{tx} follows message (origin, tx) along its
// route: the origin's send record gives destination, amount and send slot,
// the tree path and K give every hop and the slot it must be processed at,
// and every shard answers from its own canonical state. The wallet only
// presents that view and its changes over time; it never infers arrival from
// balances when this endpoint exists.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Gateway statuses of a tracked transfer.
const (
	TransferUnknown    = "unknown"    // the origin has no send record (not included, or rolled back)
	TransferInFlight   = "in_flight"  // a verified prefix of hops, the rest not processed yet
	TransferIncomplete = "incomplete" // a hop unreadable or conflicting (e.g. another branch)
	TransferCredited   = "credited"   // every hop verified on its shard's canonical chain
)

// TransferHop is one shard of a tracked transfer. Slot is the scheduled
// slot (origin slot + i×K); Block/Height/ActualSlot are the block that
// processed the message on that shard; At is the snapshot (head) the shard
// answered from. Block and At differ: a hop can be processed in block B and
// read at a later head H, and a reorg can replace B while H moves on.
type TransferHop struct {
	Shard      uint32 `json:"shard"`
	Slot       uint64 `json:"slot,string"`
	Verified   bool   `json:"verified"`
	Found      bool   `json:"found"`
	Role       string `json:"role,omitempty"`
	ActualSlot uint64 `json:"actualSlot,string,omitempty"`
	Height     uint64 `json:"height,string,omitempty"`
	Block      string `json:"block,omitempty"`
	Final      bool   `json:"final"`
	At         string `json:"at,omitempty"`
	Conflict   string `json:"conflict,omitempty"`
	Error      string `json:"error,omitempty"`
}

// TransferStatus is the gateway's view of one cross-shard transfer.
type TransferStatus struct {
	Origin uint32        `json:"origin"`
	Tx     string        `json:"tx"`
	Dst    uint32        `json:"dst"`
	Amount uint64        `json:"amount,string"`
	Status string        `json:"status"`
	Final  bool          `json:"final"`
	Hops   []TransferHop `json:"hops"`
}

// Stage condenses a status into the wallet's three levels:
//   - included: the origin shard's canonical chain has the send (hop 0
//     verified), the amount and fee are debited there;
//   - arrived: every hop verified, the destination credited the amount;
//   - final: arrived and every hop's processing block is final.
//
// Anything else is "unknown" (no send on the origin's canonical chain) or
// "incomplete" (a hop could not be read or conflicts; usually transient
// during a reorg or an unreachable shard).
func (s TransferStatus) Stage() string {
	switch s.Status {
	case TransferCredited:
		if s.Final {
			return "final"
		}
		return "arrived"
	case TransferInFlight:
		if len(s.Hops) > 0 && s.Hops[0].Verified {
			return "included"
		}
		return TransferInFlight
	}
	return s.Status
}

// stageRank orders stages for --until.
var stageRank = map[string]int{"included": 1, "arrived": 2, "final": 3}

// blocks are the processing blocks of the verified hops, the identity of a
// credit: the same stage with different blocks is a different branch.
func (s TransferStatus) blocks() []string {
	var out []string
	for _, h := range s.Hops {
		if h.Verified {
			out = append(out, h.Block)
		}
	}
	return out
}

// ErrNoTransferQuery reports a gateway without the S6 transfer endpoint.
var ErrNoTransferQuery = errors.New("gateway has no /v1/transfers endpoint (S6)")

// Transfer reads the tracked view of (origin, tx).
func (g *Gateway) Transfer(ctx context.Context, origin uint32, tx string) (TransferStatus, error) {
	var out TransferStatus
	e := g.do(ctx, "GET", "/v1/transfers/"+strconv.FormatUint(uint64(origin), 10)+"/"+tx, nil, &out)
	var api *APIError
	if errors.As(e, &api) && api.Status == http.StatusNotFound && api.Code == "" {
		// The mux's plain 404: the route does not exist (pre-S6 gateway).
		return out, ErrNoTransferQuery
	}
	if e != nil {
		return out, e
	}
	// The view must be of this transfer: never report another message's
	// status (or finality) as this one's.
	if out.Origin != origin || !strings.EqualFold(out.Tx, tx) {
		return TransferStatus{}, fmt.Errorf("gateway answered transfer %d/%s for %d/%s", out.Origin, out.Tx, origin, tx)
	}
	return out, nil
}

// TrackEvent is one observed change of a tracked transfer.
type TrackEvent struct {
	At     time.Time `json:"at"`
	Stage  string    `json:"stage"`
	Status string    `json:"status"`
	Blocks []string  `json:"blocks,omitempty"` // processing blocks of the verified hops
	// Revoked: a hop verified earlier is no longer on its shard's canonical
	// chain (it answers without a matching record, or in another block).
	Revoked bool `json:"revoked,omitempty"`
	// ArrivalRevoked: the revoked view had arrived (every hop verified); a
	// revocation of a mere inclusion or of a partial route does not set it.
	ArrivalRevoked bool `json:"arrivalRevoked,omitempty"`
	// Recredited: arrived again after an arrival was revoked (replay on the
	// new branch). A first arrival is never a re-credit, even after an
	// inclusion was revoked.
	Recredited bool   `json:"recredited,omitempty"`
	Note       string `json:"note,omitempty"`
}

// Tracking is the result of following a transfer: the last view and every
// change seen while polling.
type Tracking struct {
	Origin  uint32         `json:"origin"`
	Tx      string         `json:"tx"`
	Stage   string         `json:"stage"`
	Reached bool           `json:"reached"` // the --until stage was reached
	Status  TransferStatus `json:"status"`
	History []TrackEvent   `json:"history"`
}

// tracker records stage changes and detects revocations hop by hop: a hop
// verified earlier that now answers without a matching record, or with its
// message processed in another block, was rolled back. A hop that cannot be
// read (Error) proves nothing either way and never counts as a revocation.
type tracker struct {
	t       *Tracking
	last    string   // stage and blocks of the previous view
	best    []string // processing block of each hop verified so far, by hop index
	arrived bool     // the hops in best reached arrival (on the current branch)
	owed    bool     // an arrival was revoked and has not arrived again yet
}

func (k *tracker) observe(now time.Time, s TransferStatus) {
	stage, blocks := s.Stage(), s.blocks()
	k.t.Status, k.t.Stage = s, stage
	key := stage + fmt.Sprint(blocks)
	if key == k.last {
		return
	}
	k.last = key
	ev := TrackEvent{At: now, Stage: stage, Status: s.Status, Blocks: blocks}
	for i, b := range k.best {
		if b == "" {
			continue
		}
		var h TransferHop
		if i < len(s.Hops) {
			h = s.Hops[i]
		}
		if h.Error != "" {
			continue
		}
		if !h.Verified || h.Block != b {
			ev.Revoked = true
			break
		}
	}
	if ev.Revoked {
		ev.Note = "an earlier verified hop is no longer on its shard's canonical chain"
		if k.arrived {
			ev.ArrivalRevoked, k.owed = true, true
			ev.Note = "the earlier arrival is no longer on the canonical chains"
		}
		k.best, k.arrived = nil, false
	}
	for i, h := range s.Hops {
		if !h.Verified {
			continue
		}
		for len(k.best) <= i {
			k.best = append(k.best, "")
		}
		k.best[i] = h.Block
	}
	// Only arriving after a revoked arrival is a re-arrival, also when one
	// poll jumps straight from the old credit to the new one (all flags in
	// one event). The first arrival after a revoked inclusion is just an
	// arrival.
	if stageRank[stage] >= stageRank["arrived"] {
		if k.owed {
			ev.Recredited, k.owed = true, false
			if ev.ArrivalRevoked {
				ev.Note = "the earlier arrival was rolled back and the transfer arrived again on the new branch"
			} else {
				ev.Note = "arrived again on the new branch"
			}
		}
		k.arrived = true
	}
	k.t.History = append(k.t.History, ev)
}

// trackInterval is the polling period of Track.
var trackInterval = time.Second

// Track follows (origin, tx) until stage until is reached (and holds for one
// more poll when settle is set), window ends, or ctx is done. until "" reads
// once.
func (g *Gateway) Track(ctx context.Context, origin uint32, tx, until string, window time.Duration) (*Tracking, error) {
	if until != "" && stageRank[until] == 0 {
		return nil, fmt.Errorf("--until %q: want included, arrived or final", until)
	}
	t := &Tracking{Origin: origin, Tx: tx}
	k := &tracker{t: t}
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	for {
		s, e := g.Transfer(ctx, origin, tx)
		if errors.Is(e, ErrNoTransferQuery) {
			return nil, e
		}
		if e == nil {
			k.observe(time.Now().UTC(), s)
			if until == "" {
				t.Reached = true
				return t, nil
			}
			if stageRank[t.Stage] >= stageRank[until] {
				t.Reached = true
				return t, nil
			}
		} else if len(t.History) == 0 && until == "" {
			return nil, e
		}
		select {
		case <-ctx.Done():
			if len(t.History) == 0 {
				return nil, fmt.Errorf("transfer %d/%s: %w", origin, tx, ctx.Err())
			}
			return t, nil
		case <-time.After(trackInterval):
		}
	}
}
