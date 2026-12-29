package poa

import (
	"bytes"
	"context"
	"fmt"
	"time"

	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/signing"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// TimeoutRoute carries one SignedTimeout per request. Like votes, receivers
// verify, count and relay timeouts they had not seen.
const TimeoutRoute = "consensus/timeout/v1"

// maxBackoff caps the exponential timeout backoff at S×2^5.
const maxBackoff = 5

// SignedTimeout is one member's Timeout{Height, View} (consensus.md §3.1).
// It carries no lock: signing the same position again yields the same
// message, and a member may still vote for a late block (§3.3).
type SignedTimeout struct {
	Height, View uint64
	Member       []byte
	Signature    []byte
}

// pacer is the timeout state of a Voter, guarded by Voter.mu.
type pacer struct {
	clock func() time.Time
	// tvotes maps a (height, view) to member index → signature.
	tvotes map[position]map[int][]byte
	own    *SignedTimeout
	// paced is the head the deadline was last measured on and since when.
	paced   core.ID
	pacedAt time.Time
	// tcAt records when the pooled certificate of a height first reached its
	// view, the start of the next view's deadline.
	tcAt    map[uint64]time.Time
	toutbox chan SignedTimeout
	headID  core.ID
}

func newPacer(clock func() time.Time) pacer {
	if clock == nil {
		clock = time.Now
	}
	return pacer{clock: clock, tvotes: map[position]map[int][]byte{}, tcAt: map[uint64]time.Time{}, toutbox: make(chan SignedTimeout, 1024)}
}

// faulty is f = ⌊(n−1)/3⌋.
func faulty(n int) int { return (n - 1) / 3 }

func (v *Voter) ownTimeout() *SignedTimeout {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.pacer.own == nil {
		return nil
	}
	t := *v.pacer.own
	return &t
}

// Deadline returns when this member times out the next height on head, and
// the view it would time out (consensus.md §3.2): max(slot time, head
// arrival, previous certificate) + S×2^min(view−head.View, 5). Purely local.
func (v *Voter) deadline(head composed.Envelope, now time.Time) (time.Time, uint64, error) {
	h := head.Header.Height + 1
	ts, e := v.deps.Rules.Timestamp(h)
	if e != nil {
		return time.Time{}, 0, e
	}
	v.mu.Lock()
	if v.paced != head.ID() {
		v.paced, v.pacedAt = head.ID(), now
	}
	base := v.pacedAt
	view := head.Header.View
	if tc, ok := v.deps.Rules.Timeout(h); ok && tc.View >= view {
		view = tc.View + 1
		if at := v.tcAt[h]; at.After(base) {
			base = at
		}
	}
	v.mu.Unlock()
	if slot := time.Unix(ts, 0); slot.After(base) {
		base = slot
	}
	step := min(view-head.Header.View, maxBackoff)
	return base.Add(time.Duration(v.deps.Rules.SlotSeconds()) * time.Second << step), view, nil
}

// pace signs this member's timeout for the next height on head when its
// deadline passed or f+1 others already timed it out, and only when the
// next block's inputs are available (no timeout while waiting for data).
func (v *Voter) pace(ctx context.Context, head core.ID) error {
	b, e := v.deps.Ledger.Block(ctx, head)
	if e != nil {
		return e
	}
	p, e := composed.Unwrap(b)
	if e != nil {
		return e
	}
	now := v.clock()
	v.mu.Lock()
	v.headID = head
	if p.Header.Height > v.head {
		v.head = p.Header.Height
	}
	v.mu.Unlock()
	due, view, e := v.deadline(p, now)
	if e != nil || v.deps.Signer == nil || v.deps.Rules.PlaceholderBlocks() {
		// Placeholder blocks fill missed slots without timeout votes.
		return nil
	}
	h := p.Header.Height + 1
	pos := position{h, view}
	ms, e := v.memberSet(ctx, head)
	if e != nil {
		return e
	}
	key, e := v.deps.Signer.PublicKey(ctx)
	if e != nil {
		return e
	}
	self := -1
	for i, m := range ms {
		if m.Key.Algorithm == key.Algorithm && bytes.Equal(m.Key.Bytes, key.Bytes) {
			self = i
		}
	}
	if self < 0 {
		return nil
	}
	v.mu.Lock()
	_, signed := v.tvotes[pos][self]
	others := len(v.tvotes[pos])
	v.mu.Unlock()
	if signed || now.Before(due) && others < faulty(len(ms))+1 {
		return nil
	}
	if v.deps.Inputs != nil {
		if v.deps.Inputs.NextReady(ctx, b) != nil {
			return nil // WaitDeps: a fill block would lack the same inputs
		}
	}
	domain := TimeoutDomain(core.ID(string(p.Header.Binding)))
	sig, e := signing.Member(ctx, v.deps.Signer, signing.VerifyFunc(v.deps.Choice.VerifyVote), ms[self].Key, domain, TimeoutPayload(h, view))
	if e != nil {
		return e
	}
	st := SignedTimeout{Height: h, View: view, Member: []byte(ms[self].ID), Signature: sig}
	v.mu.Lock()
	v.pacer.own = &st
	v.acceptTimeoutLocked(st, self, ms, now)
	v.mu.Unlock()
	v.enqueueTimeout(st)
	return nil
}

func (v *Voter) serveTimeout(ctx context.Context, _ string, raw []byte) ([]byte, error) {
	var st SignedTimeout
	if e := wirecodec.Unmarshal(raw, &st); e != nil {
		return nil, fmt.Errorf("timeout: %w", e)
	}
	fresh, e := v.ReceiveTimeout(ctx, st)
	if e != nil {
		return nil, e
	}
	if fresh {
		v.enqueueTimeout(st)
	}
	return []byte{}, nil
}

// ReceiveTimeout verifies and records a timeout vote from any source and
// reports whether it was new.
func (v *Voter) ReceiveTimeout(ctx context.Context, st SignedTimeout) (bool, error) {
	v.mu.Lock()
	head, final, anchor := v.head, v.finalized, v.headID
	v.mu.Unlock()
	if anchor == "" {
		if anchor, _ = v.deps.Ledger.Head(ctx); anchor == "" {
			return false, nil
		}
	}
	if st.Height <= final || st.Height > head+voteWindow {
		return false, nil
	}
	ms, e := v.memberSet(ctx, anchor)
	if e != nil {
		return false, e
	}
	idx := -1
	for i, m := range ms {
		if bytes.Equal([]byte(m.ID), st.Member) {
			idx = i
		}
	}
	if idx < 0 {
		return false, fmt.Errorf("timeout: unknown member")
	}
	v.mu.Lock()
	_, known := v.tvotes[position{st.Height, st.View}][idx]
	v.mu.Unlock()
	if known {
		return false, nil
	}
	binding, e := v.binding(ctx)
	if e != nil {
		return false, e
	}
	if e = v.deps.Choice.VerifyVote(ctx, ms[idx].Key, TimeoutDomain(core.ID(string(binding))), TimeoutPayload(st.Height, st.View), st.Signature); e != nil {
		return false, fmt.Errorf("timeout: %w", e)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.acceptTimeoutLocked(st, idx, ms, v.clock()), nil
}

// acceptTimeoutLocked counts a verified timeout and pools a certificate once
// a quorum signed the same (height, view).
func (v *Voter) acceptTimeoutLocked(st SignedTimeout, idx int, ms []valcap.Member, now time.Time) bool {
	pos := position{st.Height, st.View}
	g := v.tvotes[pos]
	if g == nil {
		g = map[int][]byte{}
		v.tvotes[pos] = g
	}
	if _, ok := g[idx]; ok {
		return false
	}
	g[idx] = bytes.Clone(st.Signature)
	for p := range v.tvotes {
		if p.height <= v.finalized {
			delete(v.tvotes, p)
		}
	}
	if len(g) < Quorum(len(ms)) {
		return true
	}
	top := 0
	for i := range g {
		top = max(top, i)
	}
	tc := TimeoutCertificate{Height: st.Height, View: st.View, Signers: make([]byte, top/8+1)}
	for i := range ms {
		if sig, ok := g[i]; ok {
			tc.Signers[i/8] |= 0x80 >> (i % 8)
			tc.Signatures = append(tc.Signatures, sig)
		}
	}
	if v.deps.Rules.AddTimeout(tc, v.finalized) {
		v.tcAt[tc.Height] = now
		for h := range v.tcAt {
			if h <= v.finalized {
				delete(v.tcAt, h)
			}
		}
	}
	return true
}

func (v *Voter) enqueueTimeout(st SignedTimeout) {
	select {
	case v.toutbox <- st:
	default: // best effort; rebroadcast recovers
	}
}

func (v *Voter) sendTimeouts(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case st := <-v.toutbox:
			raw, e := wirecodec.Marshal(st)
			if e != nil {
				continue
			}
			_, _ = v.deps.Router.Broadcast(ctx, TimeoutRoute, raw)
		}
	}
}
