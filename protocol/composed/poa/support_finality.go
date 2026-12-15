package poa

// S5x experiment (docs: s5-drill design notes; not part of the default
// protocol): a non-root shard does not vote. Its block b is final when
//  1. b and its canonical descendants carry at least Majority distinct
//     signers (unsigned blocks do not count), and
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
	// Depth bounds the blocks below the head examined per round.
	Depth int `json:"depth,omitempty"`
}

type SupportFinalityDeps struct {
	Protocol *composed.Protocol `json:"protocol"`
	Ledger   FloorLedger        `json:"ledger"`
	Parent   ParentView         `json:"parent"`
}

// SupportFinality is the tracker worker.
type SupportFinality struct {
	c        SupportFinalityConfig
	d        SupportFinalityDeps
	interval time.Duration
	mu       sync.Mutex
	height   uint64
	id       core.ID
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
func (s *SupportFinality) Check(ctx context.Context) (uint64, error) {
	l := s.d.Protocol.Layout()
	head, e := s.d.Ledger.Head(ctx)
	if e != nil {
		return 0, e
	}
	cur, _ := s.Final()
	// Walk down from the head collecting producers: support[h] = distinct
	// signers of blocks h..head on the canonical chain.
	type entry struct {
		id      core.ID
		height  uint64
		support int
	}
	var chain []entry
	seen := map[string]bool{}
	id := head
	for i := 0; i < s.c.Depth; i++ {
		b, e := s.d.Ledger.Block(ctx, id)
		if e != nil {
			return cur, e
		}
		v, e := composed.Unwrap(b)
		if e != nil {
			return cur, e
		}
		if v.Header.Height <= cur || v.Header.Height == 0 {
			break
		}
		if len(v.Header.Producer) != 0 {
			seen[string(v.Header.Producer)] = true
		}
		chain = append(chain, entry{id, v.Header.Height, len(seen)})
		id = core.ID(string(v.Header.Parent))
	}
	final, finalID := cur, core.ID("")
	for i := len(chain) - 1; i >= 0; i-- {
		b := chain[i]
		if b.support < s.c.Majority {
			break
		}
		slot, e := l.Slot(b.height)
		if e != nil {
			return final, e
		}
		at := slot + l.Delay
		if at < l.Activation[s.c.Parent] {
			break
		}
		a, ok, e := s.d.Parent.Anchor(s.c.Parent, at-l.Activation[s.c.Parent])
		if e != nil || !ok || a.Refs[l.Shard] != b.id {
			break
		}
		final, finalID = b.height, b.id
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
