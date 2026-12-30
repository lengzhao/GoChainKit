package gateway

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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/cap/query/transferapi"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/client/httpapi"
)

const (
	TransferUnknown    = transferapi.TransferUnknown
	TransferInFlight   = transferapi.TransferInFlight
	TransferIncomplete = transferapi.TransferIncomplete
	TransferCredited   = transferapi.TransferCredited
)

type TransferHop = transferapi.TransferHop
type TransferStatus transferapi.TransferStatus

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
	return evaluateTransfer(s).stage
}

type transferView struct {
	status TransferStatus
	stage  string
}

// evaluateTransfer keeps the input immutable. An invalid route cannot prove
// a destination credit, but a valid source inclusion can still be observed.
func evaluateTransfer(s TransferStatus) transferView {
	routeOK := !s.badRoute()
	credited := routeOK && s.Status == TransferCredited
	claimedFinal := s.Final
	copied := false
	for i, h := range s.Hops {
		valid := !s.badHop(i) && (i == 0 && h.Shard == s.Origin || i > 0 && routeOK)
		if !valid || claimedFinal && !h.Final {
			credited = false
		}
		// Older gateways used Final for PoA confirmations. A missing or
		// contradictory checkpoint cannot prove finality, even after arrival.
		missing := h.Finality == nil || !h.Finality.Matches(h.Shard, h.Height, h.Block) || h.Finality.Final != h.Final
		if !valid || missing && (h.Final || h.Finality != nil) {
			if !copied {
				s.Hops = slices.Clone(s.Hops)
				copied = true
			}
			if !valid {
				s.Hops[i].Verified = false
			}
			s.Hops[i].Final = false
			s.Hops[i].Finality = nil
			s.Final = false
		}
	}
	if credited {
		if s.Final {
			return transferView{s, "final"}
		}
		return transferView{s, "arrived"}
	}
	s.Final = false
	switch s.Status {
	case TransferInFlight:
		if len(s.Hops) > 0 && s.Hops[0].Verified {
			return transferView{s, "included"}
		}
	case TransferUnknown, TransferIncomplete:
	default:
		s.Status = TransferIncomplete
	}
	return transferView{s, s.Status}
}

// badRoute reports a credit whose shape no shard could have produced. Phase
// one transfers go between direct tree neighbours only (2026-12-16
// architecture, shard numbering and phase-one transfers): exactly the source
// and the destination hop. The transfer payload refuses zero amounts.
func (s TransferStatus) badRoute() bool {
	return len(s.Hops) != 2 || s.Hops[0].Shard != s.Origin || s.Hops[1].Shard != s.Dst || !shard.Adjacent(s.Origin, s.Dst) || s.Amount.IsZero()
}

// badHop reports hop i of a credit as unproven or contradictory. Besides the
// shard's own record (found in a non-blank block, no read error, no
// conflict) the route must be consistent with the slot rules (2026-12-16
// architecture: K > 0 and slot h references its neighbours at exactly h−K;
// the gateway derives global slot = activation + height):
//   - the first hop sent the message, the last one credited it, any hop
//     between forwarded it;
//   - a hop's processing slot, when given, is its scheduled slot;
//   - its local height never exceeds its global slot;
//   - every hop is scheduled strictly after the previous one.
func (s TransferStatus) badHop(i int) bool {
	h := s.Hops[i]
	if !h.Verified || !h.Found || strings.TrimSpace(h.Block) == "" || h.Error != "" || h.Conflict != "" {
		return true
	}
	role := "forwarded"
	switch i {
	case 0:
		role = "sent"
	case len(s.Hops) - 1:
		role = TransferCredited
	}
	if h.Role != role {
		return true
	}
	if h.ActualSlot != 0 && h.ActualSlot != h.Slot || h.Height > h.Slot {
		return true
	}
	return i > 0 && h.Slot <= s.Hops[i-1].Slot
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
func (g *Gateway) Transfer(ctx context.Context, origin uint64, tx string) (TransferStatus, error) {
	v, err := g.readTransfer(ctx, origin, tx)
	return v.status, err
}

func (g *Gateway) readTransfer(ctx context.Context, origin uint64, tx string) (transferView, error) {
	var out TransferStatus
	e := g.do(ctx, "GET", "/v1/transfers/"+strconv.FormatUint(uint64(origin), 10)+"/"+tx, nil, &out)
	var api *httpapi.APIError
	if errors.As(e, &api) && api.Status == http.StatusNotFound && api.Code == "" {
		// The mux's plain 404: the route does not exist (pre-S6 gateway).
		return transferView{}, ErrNoTransferQuery
	}
	if e != nil {
		return transferView{}, e
	}
	// The view must be of this transfer: never report another message's
	// status (or finality) as this one's.
	if out.Origin != origin || !strings.EqualFold(out.Tx, tx) {
		return transferView{}, fmt.Errorf("gateway answered transfer %d/%s for %d/%s", out.Origin, out.Tx, origin, tx)
	}
	return evaluateTransfer(out), nil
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
	Origin  uint64         `json:"origin"`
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

func (k *tracker) observe(now time.Time, view transferView) {
	s, stage := view.status, view.stage
	blocks := s.blocks()
	k.t.Status, k.t.Stage = s, stage
	key := stage + fmt.Sprint(blocks)
	ev := TrackEvent{At: now, Stage: stage, Status: s.Status, Blocks: blocks}
	for i, b := range k.best {
		if b == "" {
			continue
		}
		// A failed upstream read may leave the rest of the route unknown.
		if i >= len(s.Hops) && s.Status == TransferIncomplete {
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
	// The same verified prefix may first reflect an outage and then a proven conflict.
	if key == k.last && !ev.Revoked {
		return
	}
	k.last = key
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

func ValidStage(s string) bool { return stageRank[s] != 0 }

// Track follows (origin, tx) until the requested stage is reached, the
// window ends, or ctx is done. An empty stage reads once.
func (g *Gateway) Track(ctx context.Context, origin uint64, tx, until string, window time.Duration) (*Tracking, error) {
	if until != "" && !ValidStage(until) {
		return nil, fmt.Errorf("--until %q: want included, arrived or final", until)
	}
	t := &Tracking{Origin: origin, Tx: tx}
	k := &tracker{t: t}
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	for {
		s, e := g.readTransfer(ctx, origin, tx)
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
		case <-time.After(g.interval()):
		}
	}
}
