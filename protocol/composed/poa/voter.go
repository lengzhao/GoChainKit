package poa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	messagecap "github.com/lengzhao/GoChainKit/cap/message"
	"github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"os"
	"sync"
	"time"
)

// VoteRoute carries one SignedVote per request; receivers verify, count and
// relay votes they had not seen, so votes reach members beyond one hop.
const VoteRoute = "consensus/vote/v1"

// voteWindow bounds how far above the local head a vote target may be.
const voteWindow = 64

// SignedVote is one member's signature over a Vote.
type SignedVote struct {
	Vote
	Member    []byte
	Signature []byte
}

// Evidence is a self-verifiable proof that Member signed two conflicting votes:
// "double" (two targets at the same height) or "surround" (one vote's
// source..target span strictly contains the other's).
type Evidence struct {
	Kind   string
	Member []byte
	A, B   SignedVote
}

// conflict classifies two distinct votes by the same member.
func conflict(a, b Vote) string {
	switch {
	case a.Target.Height == b.Target.Height:
		return "double"
	case a.Source.Height < b.Source.Height && b.Target.Height < a.Target.Height,
		b.Source.Height < a.Source.Height && a.Target.Height < b.Target.Height:
		return "surround"
	}
	return ""
}

type VoterConfig struct {
	// LockFile persists the voting lock (highest target and source voted)
	// before each signature. Required for members; a restarted member never
	// signs a double or surround vote against its own history.
	LockFile string `json:"lockFile,omitempty"`
	// EvidenceFile, if set, receives one JSON Evidence per line.
	EvidenceFile string `json:"evidenceFile,omitempty"`
	// Interval polls the local head (default 100ms); Rebroadcast resends the
	// latest own vote so peers that missed it, e.g. across a healed
	// partition, still receive it (default 1s).
	Interval    string `json:"interval,omitempty"`
	Rebroadcast string `json:"rebroadcast,omitempty"`
	// Experiment S5x (node-local, not part of the protocol):
	// Gating "support" votes for a head once every neighbor block it
	// references has Majority distinct signers (default "finality": the
	// references must be finalized). NoVotes keeps timeouts but never votes
	// (a non-root shard whose finality comes from signatures and its
	// parent's anchor).
	Gating   string `json:"gating,omitempty"`
	Majority int    `json:"majority,omitempty"`
	NoVotes  bool   `json:"noVotes,omitempty"`
	// NoTimeouts never signs timeout votes (S5x placeholder mode: missed
	// slots get deterministic placeholders, not TC fill blocks).
	NoTimeouts bool `json:"noTimeouts,omitempty"`
	// Clock drives timeout votes only (consensus.md §3.2); never validation.
	Clock func() time.Time `json:"-"`
}
type VoterDeps struct {
	Choice *Choice                  `json:"choice"`
	Ledger core.ChainStore          `json:"ledger"`
	Router messagecap.MessageRouter `json:"router"`
	// Signer is optional: without it the node only verifies, aggregates and
	// relays votes (for example a non-member or a relay-only node).
	Signer signer.Signer `json:"signer,omitempty"`
	// Rules receives timeout certificates aggregated from timeout votes and
	// schedules this member's own timeout votes.
	Rules *Rules `json:"rules"`
	// Inputs, if set, gates timeout votes on holding every input of the next
	// block (neighbor references); without them a member waits instead. It
	// also gates votes on the head's references being final.
	Inputs Inputs `json:"inputs,omitempty"`
}

// supportInputs is implemented by protocols offering S5x support gating.
type supportInputs interface {
	Supported(ctx context.Context, b core.Block, need int) error
}

// Inputs reports the neighbor dependencies of blocks (consensus.md §3.2,
// §5.1); an error means waiting for them.
type Inputs interface {
	// NextReady reports whether the next block on parent can be built and
	// checked locally (WaitDeps).
	NextReady(ctx context.Context, chain core.ChainStore, parent core.Block) error
	// Settled reports whether every neighbor reference of b is finalized
	// in its shard. Members vote for a head only then: a justified block can
	// never be invalidated by an ordinary neighbor reorg, and a SafetyHalt
	// of a neighbor stops votes. Members never vote for an ancestor instead.
	Settled(ctx context.Context, b core.Block) error
}

type voteLock struct{ Target, Source uint64 }

// Voter is a node worker: it votes for each new canonical head when the local
// signer is a member, aggregates votes into certificates for the Choice and
// records equivocation evidence.
type Voter struct {
	deps                  VoterDeps
	gating                string
	majority              int
	noVotes               bool
	noTimeouts            bool
	interval, rebroadcast time.Duration
	lock                  durable
	evidenceFile          string

	mu        sync.Mutex
	locked    voteLock
	own       *SignedVote
	byMember  map[string][]SignedVote    // member → retained votes
	groups    map[string]map[int][]byte  // vote key → member index → signature
	members   map[string][]valcap.Member // anchor → set (static sets resolve once)
	evidence  []Evidence
	reported  map[string]bool
	finalized uint64
	head      uint64
	// unsettled is the head last skipped because its references were not
	// final yet; Run asks again for it.
	unsettled core.ID
	outbox    chan SignedVote
	used      bool
	pacer
}

func NewVoter(c VoterConfig, d VoterDeps) (*Voter, error) {
	if d.Choice == nil || d.Ledger == nil || d.Router == nil || d.Rules == nil {
		return nil, fmt.Errorf("PoA voter: choice, rules, ledger and router required")
	}
	if d.Signer != nil && c.LockFile == "" {
		return nil, fmt.Errorf("PoA voter: signing member requires lockFile")
	}
	parse := func(s, def string) (time.Duration, error) {
		if s == "" {
			s = def
		}
		v, e := time.ParseDuration(s)
		if e != nil || v <= 0 {
			return 0, fmt.Errorf("PoA voter: invalid duration %q", s)
		}
		return v, nil
	}
	interval, e := parse(c.Interval, "100ms")
	if e != nil {
		return nil, e
	}
	rebroadcast, e := parse(c.Rebroadcast, "1s")
	if e != nil {
		return nil, e
	}
	if c.Gating != "" && c.Gating != "finality" && c.Gating != "support" {
		return nil, fmt.Errorf("PoA voter: unknown gating %q", c.Gating)
	}
	if c.Gating == "support" && c.Majority <= 0 {
		return nil, fmt.Errorf("PoA voter: support gating needs majority")
	}
	v := &Voter{gating: c.Gating, majority: c.Majority, noVotes: c.NoVotes, noTimeouts: c.NoTimeouts, deps: d, interval: interval, rebroadcast: rebroadcast, lock: durable{c.LockFile}, evidenceFile: c.EvidenceFile,
		byMember: map[string][]SignedVote{}, groups: map[string]map[int][]byte{}, members: map[string][]valcap.Member{},
		reported: map[string]bool{}, outbox: make(chan SignedVote, 1024)}
	v.pacer = newPacer(c.Clock)
	if _, e = v.lock.load(&v.locked); e != nil {
		return nil, fmt.Errorf("PoA voter lock: %w", e)
	}
	return v, nil
}

// Lock returns the persisted voting lock.
func (v *Voter) Lock() (target, source uint64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.locked.Target, v.locked.Source
}

// Evidence returns equivocation proofs detected so far.
func (v *Voter) Evidence() []Evidence {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]Evidence(nil), v.evidence...)
}

func (v *Voter) Run(ctx context.Context) error {
	v.mu.Lock()
	if v.used {
		v.mu.Unlock()
		return core.ErrClosed
	}
	v.used = true
	v.mu.Unlock()
	reg, e := v.deps.Router.Register(VoteRoute, v.serve)
	if e != nil {
		return e
	}
	defer reg.Close()
	treg, e := v.deps.Router.Register(TimeoutRoute, v.serveTimeout)
	if e != nil {
		return e
	}
	defer treg.Close()
	var senders sync.WaitGroup
	senders.Add(2)
	go func() { defer senders.Done(); v.send(ctx) }()
	go func() { defer senders.Done(); v.sendTimeouts(ctx) }()
	defer senders.Wait()
	poll := time.NewTicker(v.interval)
	defer poll.Stop()
	again := time.NewTicker(v.rebroadcast)
	defer again.Stop()
	var last core.ID
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-again.C:
			v.mu.Lock()
			own := v.own
			v.mu.Unlock()
			if own != nil {
				v.enqueue(*own)
			}
			if t := v.ownTimeout(); t != nil {
				v.enqueueTimeout(*t)
			}
		case <-poll.C:
			head, e := v.deps.Ledger.Head(ctx)
			if e != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return e
			}
			v.mu.Lock()
			waiting := v.unsettled == head
			v.mu.Unlock()
			if head != last || waiting {
				if e = v.onHead(ctx, head); e != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return e
				}
				last = head
			}
			if e = v.pace(ctx, head); e != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return e
			}
		}
	}
}

// finalizedHeight reads the finalized height from a header of either
// finality format: FFG certificates, or (S5x phase 2, where this voter only
// sends timeouts) BlockVotes tallies.
func finalizedHeight(t composed.Envelope) (uint64, error) {
	f, e := HeaderFinality(t)
	if e == nil {
		return f.Finalized.Height, nil
	}
	if bf, e2 := BlockVotesState(t); e2 == nil {
		return bf.Finalized.Height, nil
	}
	return 0, e
}

// onHead updates local progress and, for members, votes for the new head.
// Only local failures (storage, lock persistence, signer) are returned.
func (v *Voter) onHead(ctx context.Context, head core.ID) error {
	b, e := v.deps.Ledger.Block(ctx, head)
	if e != nil {
		return e
	}
	t, e := composed.Unwrap(b)
	if e != nil {
		return e
	}
	fin, e := finalizedHeight(t)
	if e != nil {
		return e
	}
	v.mu.Lock()
	v.head, v.finalized = t.Header.Height, fin
	v.mu.Unlock()
	if v.deps.Signer == nil || t.Header.Height == 0 {
		return nil
	}
	ms, e := v.memberSetOf(ctx, b)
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
	if v.noVotes {
		return nil
	}
	if v.deps.Inputs != nil {
		settled := v.deps.Inputs.Settled
		if v.gating == "support" {
			s, ok := v.deps.Inputs.(supportInputs)
			if !ok {
				return fmt.Errorf("PoA voter: support gating needs a protocol with Supported")
			}
			settled = func(ctx context.Context, b core.Block) error { return s.Supported(ctx, b, v.majority) }
		}
		if e := settled(ctx, b); e != nil {
			v.mu.Lock()
			v.unsettled = head
			v.mu.Unlock()
			return nil // retried by Run until the neighbors finalize
		}
	}
	v.mu.Lock()
	v.unsettled = ""
	v.mu.Unlock()
	f, e := HeaderFinality(t) // vote messages exist only under FFG headers
	if e != nil {
		return e
	}
	vote := Vote{Source: f.Justified, Target: checkpointOf(t)}
	domain, payload, e := VoteSigning(t.Header.Binding, vote)
	if e != nil {
		return e
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	// Voting rules: strictly increasing target height (no double vote) and
	// non-decreasing source height (with increasing targets, no surround).
	if vote.Target.Height <= v.locked.Target || vote.Source.Height < v.locked.Source {
		return nil
	}
	next := voteLock{Target: vote.Target.Height, Source: vote.Source.Height}
	if e = v.lock.store(next); e != nil {
		return fmt.Errorf("PoA voter lock: %w", e)
	}
	v.locked = next
	sig, e := v.deps.Signer.Sign(ctx, domain, payload)
	if e != nil {
		return e
	}
	sv := SignedVote{Vote: vote, Member: []byte(ms[self].ID), Signature: sig}
	v.own = &sv
	v.acceptLocked(sv, self, ms)
	v.enqueue(sv)
	return nil
}

func (v *Voter) memberSet(ctx context.Context, anchor core.ID) ([]valcap.Member, error) {
	return v.memberSetOf(ctx, anchorBlock(anchor))
}

func (v *Voter) memberSetOf(ctx context.Context, b core.Block) ([]valcap.Member, error) {
	anchor := b.ID()
	v.mu.Lock()
	ms, ok := v.members[string(anchor)]
	v.mu.Unlock()
	if ok {
		return ms, nil
	}
	ms, e := v.deps.Choice.membersOf(ctx, b)
	if e != nil {
		return nil, e
	}
	v.mu.Lock()
	if len(v.members) > 4*voteWindow {
		clear(v.members)
	}
	v.members[string(anchor)] = ms
	v.mu.Unlock()
	return ms, nil
}

// serve verifies one inbound vote and relays it when it was new.
func (v *Voter) serve(ctx context.Context, _ string, raw []byte) ([]byte, error) {
	var sv SignedVote
	if e := jsoncodec.Strict(raw, &sv); e != nil {
		return nil, fmt.Errorf("vote: %w", e)
	}
	fresh, e := v.Receive(ctx, sv)
	if e != nil {
		return nil, e
	}
	if fresh {
		v.enqueue(sv)
	}
	return []byte{}, nil
}

// errStale marks votes outside the retained window; they are dropped quietly.
var errStale = errors.New("vote outside retained window")

// Receive verifies and records a vote from any source. It reports whether the
// vote was new (and therefore worth relaying).
func (v *Voter) Receive(ctx context.Context, sv SignedVote) (bool, error) {
	v.mu.Lock()
	head, final := v.head, v.finalized
	v.mu.Unlock()
	if sv.Target.Height <= final || sv.Target.Height > head+voteWindow {
		return false, nil
	}
	if v.known(sv) { // relayed duplicates cost no signature verification
		return false, nil
	}
	ms, e := v.memberSet(ctx, core.ID(string(sv.Target.ID)))
	if e != nil {
		return false, e
	}
	idx := -1
	for i, m := range ms {
		if bytes.Equal([]byte(m.ID), sv.Member) {
			idx = i
		}
	}
	if idx < 0 {
		return false, fmt.Errorf("vote: unknown member")
	}
	binding, e := v.binding(ctx)
	if e != nil {
		return false, e
	}
	domain, payload, e := VoteSigning(binding, sv.Vote)
	if e != nil {
		return false, e
	}
	if e = v.deps.Choice.deps.Verifier.Verify(ctx, ms[idx].Key, domain, payload, sv.Signature); e != nil {
		return false, fmt.Errorf("vote: %w", e)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.acceptLocked(sv, idx, ms), nil
}

// known reports whether the identical signed vote is already recorded.
func (v *Voter) known(sv SignedVote) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, p := range v.byMember[string(sv.Member)] {
		if p.Source.equal(sv.Source) && p.Target.equal(sv.Target) && bytes.Equal(p.Signature, sv.Signature) {
			return true
		}
	}
	return false
}

func (v *Voter) binding(ctx context.Context) ([]byte, error) {
	head, e := v.deps.Ledger.Head(ctx)
	if e != nil {
		return nil, e
	}
	b, e := v.deps.Ledger.Block(ctx, head)
	if e != nil {
		return nil, e
	}
	t, e := composed.Unwrap(b)
	return t.Header.Binding, e
}

// acceptLocked records a verified vote. The first vote per member and target
// height counts; any conflicting vote yields evidence and is not counted.
func (v *Voter) acceptLocked(sv SignedVote, idx int, ms []valcap.Member) bool {
	member := string(sv.Member)
	prior := v.byMember[member][:0]
	for _, p := range v.byMember[member] {
		if p.Target.Height > v.finalized {
			prior = append(prior, p)
		}
	}
	v.byMember[member] = prior
	counted := true
	for _, p := range prior {
		if p.Vote.Source.equal(sv.Source) && p.Vote.Target.equal(sv.Target) {
			return false
		}
		if kind := conflict(p.Vote, sv.Vote); kind != "" {
			v.reportLocked(Evidence{Kind: kind, Member: sv.Member, A: p, B: sv})
			if kind == "double" {
				counted = false
			}
		}
	}
	v.byMember[member] = append(v.byMember[member], sv)
	if !counted {
		return true
	}
	key, _ := json.Marshal(sv.Vote)
	g := v.groups[string(key)]
	if g == nil {
		g = map[int][]byte{}
		v.groups[string(key)] = g
	}
	g[idx] = sv.Signature
	if len(g) >= Quorum(len(ms)) {
		cert := Certificate{Vote: sv.Vote, Signers: make([]byte, (len(ms)+7)/8)}
		for i := range ms {
			if sig, ok := g[i]; ok {
				cert.Signers[i/8] |= 0x80 >> (i % 8)
				cert.Signatures = append(cert.Signatures, sig)
			}
		}
		v.deps.Choice.AddCertificate(cert, v.finalized)
	}
	for k := range v.groups {
		var vote Vote
		if json.Unmarshal([]byte(k), &vote) == nil && vote.Target.Height <= v.finalized {
			delete(v.groups, k)
		}
	}
	return true
}

func (v *Voter) reportLocked(ev Evidence) {
	key, _ := json.Marshal([]any{ev.Kind, ev.Member, ev.A.Vote, ev.B.Vote})
	if v.reported[string(key)] {
		return
	}
	v.reported[string(key)] = true
	v.evidence = append(v.evidence, ev)
	if v.evidenceFile == "" {
		return
	}
	line, _ := json.Marshal(ev)
	f, e := os.OpenFile(v.evidenceFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if e != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Sync()
	_ = f.Close()
}

func (v *Voter) enqueue(sv SignedVote) {
	select {
	case v.outbox <- sv:
	default: // relay is best effort; rebroadcast and later votes recover
	}
}

func (v *Voter) send(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case sv := <-v.outbox:
			raw, e := json.Marshal(sv)
			if e != nil {
				continue
			}
			_, _ = v.deps.Router.Broadcast(ctx, VoteRoute, raw)
		}
	}
}
