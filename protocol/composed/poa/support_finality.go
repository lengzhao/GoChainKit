package poa

// S5x experiment (docs: s5-drill design notes; not part of the default
// protocol): a non-root shard does not vote. Its block b is final when
//  1. b and its canonical descendants carry at least Majority distinct
//     signers (unsigned blocks do not count) of one member-set epoch at or
//     after b's own (a pre-authorized new set may cover the old set's tail;
//     epochs are never pooled, shardcap.Support), and
//  2. the parent shard's finalized chain, at the fixed offset slot(b)+K,
//     references exactly b.
// The tracker evaluates both on the local ledger and the parent view of the
// neighbor service, persists the result as the ledger's finality floor and
// serves it on GET /v1/finality/support. It is node-local and never changes
// block validity.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("protocol/composed/poa/support-finality", NewSupportFinality) }

// ParentView is the neighbor service's view of the parent shard.
type ParentView interface {
	// Anchor returns the parent's block at a local height on the chain of
	// its finality checkpoint; false above it.
	Anchor(shard uint32, height uint64) (shardcap.NeighborHeader, bool, error)
}

// FloorLedger is the ledger side: reads and the finality floor.
type FloorLedger interface {
	core.ChainStore
	core.LedgerBound
	RaiseFloor(ctx context.Context, id core.ID) error
}

type SupportFinalityConfig struct {
	Majority int    `json:"majority"`
	Parent   uint32 `json:"parent"`
	Interval string `json:"interval,omitempty"`
	// Depth bounds the heights whose anchors one Check verifies (a batch);
	// the next Check continues from there, so no height is skipped.
	Depth int `json:"depth,omitempty"`
	// Declarations > 0 (S5.9) confirms the parent anchor from the parent's
	// own signed declarations: that many distinct same-epoch signers on the
	// parent's canonical branch whose claims reach the anchor height. The
	// parent view must then be a DeclaredView. 0 keeps the S5x rule (the
	// parent's verified finality checkpoint).
	Declarations int `json:"declarations,omitempty"`
}

// DeclaredView is the S5.9 parent view: the parent's canonical block at a
// height when its signers declared it final, and the highest such block.
type DeclaredView interface {
	Declared(shard uint32, height uint64, need int) (shardcap.NeighborHeader, shardcap.NeighborHeader, bool, error)
}

type SupportFinalityDeps struct {
	Protocol *composed.Protocol `json:"protocol"`
	Ledger   FloorLedger        `json:"ledger"`
	Parent   ParentView         `json:"parent"`
	// Members gives the epoch of each height under a pre-authorized
	// handover schedule; nil means a single epoch.
	Members interface{ EpochAt(uint64) uint32 } `json:"members,omitempty"`
}

// SupportFinality is the tracker worker.
type SupportFinality struct {
	c        SupportFinalityConfig
	d        SupportFinalityDeps
	interval time.Duration
	mu       sync.Mutex
	height   uint64
	id       core.ID
	// scan caches the producers of the unfinalized suffix (Check is
	// single-threaded: Run is its only caller besides tests).
	scan suffixScan
	// Conflict is set when the parent's declared anchor for the current
	// final height references another block of this shard (isolation alarm:
	// two valid, mutually exclusive finality claims). Never cleared here.
	Conflict error
}

// suffixScan holds the producers of heights (base, tip] on the chain ending
// at tip, so a Check reads only blocks added since the last one. It is
// dropped when the head no longer extends tip (a reorg or rewind).
type suffixScan struct {
	base  uint64
	tip   core.ID
	tipH  uint64
	prods []string // prods[i] is the producer at height base+1+i ("" unsigned)
	// Reads counts ledger block reads by the scan (tests and metrics).
	Reads int
}

func NewSupportFinality(c SupportFinalityConfig, d SupportFinalityDeps) (*SupportFinality, error) {
	if d.Protocol == nil || d.Ledger == nil || d.Parent == nil || d.Protocol.Layout() == nil {
		return nil, fmt.Errorf("support finality: sharded protocol, ledger and parent view required")
	}
	if c.Majority <= 0 {
		return nil, fmt.Errorf("support finality: majority required")
	}
	if c.Depth <= 0 {
		c.Depth = 2048
	}
	iv := 200 * time.Millisecond
	if c.Interval != "" {
		v, e := time.ParseDuration(c.Interval)
		if e != nil || v <= 0 {
			return nil, fmt.Errorf("support finality: invalid interval %q", c.Interval)
		}
		iv = v
	}
	return &SupportFinality{c: c, d: d, interval: iv}, nil
}

// Final returns the highest block the tracker found final.
func (s *SupportFinality) Final() (uint64, core.ID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.height, s.id
}

// Check runs one evaluation and returns the new final height.
//
// Signer support is monotone in height: a lower block has every signer of
// a higher one among its descendants, and its epoch is not later, so every
// epoch that may support the higher block may support it too. So the
// tracker walks down from the head only until one eligible epoch holds
// Majority distinct signers (height top); every block at or below top meets
// condition 1. Condition 2 (the parent's
// finalized anchor) is then checked height by height upward from the current
// final block, reading block IDs through the ledger's height index, and the
// walk stops at the first height without the exact anchor: no height is ever
// skipped. Each call checks at most Depth heights and resumes on the next.
func (s *SupportFinality) Check(ctx context.Context) (uint64, error) {
	l := s.d.Protocol.Layout()
	head, e := s.d.Ledger.Head(ctx)
	if e != nil {
		return 0, e
	}
	cur, curID := s.Final()
	if cur == 0 && curID == "" {
		// Resume from the persisted floor: it was proven before.
		if fl, ok := s.d.Ledger.(interface {
			FinalityFloor(context.Context) (core.ID, error)
		}); ok {
			if id, e := fl.FinalityFloor(ctx); e == nil && id != "" {
				if b, e := s.d.Ledger.Block(ctx, id); e == nil {
					if v, e := composed.Unwrap(b); e == nil {
						cur, curID = v.Header.Height, id
						s.mu.Lock()
						s.height, s.id = cur, curID
						s.mu.Unlock()
					}
				}
			}
		}
	}
	index, ok := s.d.Ledger.(chaincap.AncestorIndex)
	if !ok {
		return cur, fmt.Errorf("support finality: ledger has no height index")
	}
	s.checkConflict(cur, curID)
	// Condition 1: highest height whose suffix holds a signer majority.
	top, found, e := s.scanSuffix(ctx, index, head, cur)
	if e != nil || !found {
		return cur, e
	}
	final, finalID := cur, core.ID("")
	for h := cur + 1; h <= top && h <= cur+uint64(s.c.Depth); h++ {
		id, e := index.AncestorAt(ctx, head, h)
		if e != nil {
			return final, e
		}
		slot, e := l.Slot(h)
		if e != nil {
			return final, e
		}
		at := slot + l.Delay
		if at < l.Activation[s.c.Parent] {
			break
		}
		a, ok, e := s.anchor(at - l.Activation[s.c.Parent])
		if e != nil || !ok || a.Refs[l.Shard] != id {
			break
		}
		final, finalID = h, id
	}
	if finalID == "" {
		return cur, nil
	}
	if e := s.d.Ledger.RaiseFloor(ctx, finalID); e != nil {
		return cur, e
	}
	s.mu.Lock()
	s.height, s.id = final, finalID
	s.mu.Unlock()
	return final, nil
}

// anchor returns the parent's block at its local height when it counts as
// final for this shard: declared (S5.9) or on the parent's verified
// finality checkpoint chain (S5x).
func (s *SupportFinality) anchor(height uint64) (shardcap.NeighborHeader, bool, error) {
	if s.c.Declarations > 0 {
		dv, ok := s.d.Parent.(DeclaredView)
		if !ok {
			return shardcap.NeighborHeader{}, false, fmt.Errorf("support finality: parent view has no declarations")
		}
		a, _, ok, e := dv.Declared(s.c.Parent, height, s.c.Declarations)
		return a, ok, e
	}
	return s.d.Parent.Anchor(s.c.Parent, height)
}

// checkConflict raises the isolation alarm when the parent's confirmed
// anchor for the current final height names a different block of this
// shard. The local floor is never moved back.
func (s *SupportFinality) checkConflict(cur uint64, curID core.ID) {
	if cur == 0 || s.Conflict != nil {
		return
	}
	l := s.d.Protocol.Layout()
	slot, e := l.Slot(cur)
	if e != nil || slot+l.Delay < l.Activation[s.c.Parent] {
		return
	}
	a, ok, e := s.anchor(slot + l.Delay - l.Activation[s.c.Parent])
	if e != nil || !ok {
		return
	}
	if got := a.Refs[l.Shard]; got != "" && got != curID {
		s.Conflict = fmt.Errorf("parent %d final anchor %x references %x, local final %x at %d", s.c.Parent, []byte(a.ID), []byte(got), []byte(curID), cur)
	}
}

// scanSuffix returns the highest height above cur whose suffix up to head
// has Majority distinct producers of one epoch at or after its own. It reuses the cached producers when head
// extends the cached tip and drops them otherwise.
func (s *SupportFinality) scanSuffix(ctx context.Context, index chaincap.AncestorIndex, head core.ID, cur uint64) (uint64, bool, error) {
	c := &s.scan
	hb, e := s.d.Ledger.Block(ctx, head)
	c.Reads++
	if e != nil {
		return 0, false, e
	}
	hv, e := composed.Unwrap(hb)
	if e != nil {
		return 0, false, e
	}
	headH := hv.Header.Height
	valid := c.tip != "" && c.base <= cur && cur <= c.tipH && c.tipH <= headH
	if valid {
		id, e := index.AncestorAt(ctx, head, c.tipH)
		valid = e == nil && id == c.tip
	}
	if !valid {
		*c = suffixScan{base: cur, tipH: cur, Reads: c.Reads}
	}
	// Drop heights that became final.
	if cur > c.base {
		c.prods = c.prods[cur-c.base:]
		c.base = cur
	}
	// Read the blocks above the cached tip, newest first.
	var fresh []string
	for id, v := head, hv; v.Header.Height > c.tipH; {
		fresh = append(fresh, string(v.Header.Producer))
		if v.Header.Height == c.tipH+1 {
			break
		}
		id = core.ID(string(v.Header.Parent))
		b, e := s.d.Ledger.Block(ctx, id)
		c.Reads++
		if e != nil {
			return 0, false, e
		}
		if v, e = composed.Unwrap(b); e != nil {
			return 0, false, e
		}
	}
	for i := len(fresh) - 1; i >= 0; i-- {
		c.prods = append(c.prods, fresh[i])
	}
	c.tip, c.tipH = head, headH
	seen := shardcap.Support{}
	for i := len(c.prods) - 1; i >= 0; i-- {
		h := c.base + 1 + uint64(i)
		ep := s.epoch(h)
		seen.Add(ep, core.ID(c.prods[i]))
		if seen.Met(ep, s.c.Majority) {
			return h, true, nil
		}
	}
	return 0, false, nil
}

func (s *SupportFinality) epoch(h uint64) uint32 {
	if s.d.Members == nil {
		return 0
	}
	return s.d.Members.EpochAt(h)
}

func (s *SupportFinality) Run(ctx context.Context) error {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		_, _ = s.Check(ctx) // missing data: try again next round
	}
}

func (s *SupportFinality) Protocol() core.ProtocolDescriptor { return s.d.Protocol.Protocol() }
func (s *SupportFinality) LedgerID() *core.LedgerIdentity    { return s.d.Ledger.LedgerID() }

// Routes serves the tracker's finality.
func (s *SupportFinality) Routes() []httpcap.Route {
	return []httpcap.Route{{Pattern: "GET /v1/finality/support", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		h, id := s.Final()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"height": h, "id": hex.EncodeToString([]byte(id))})
	})}}
}

var _ httpcap.RouteProvider = (*SupportFinality)(nil)
