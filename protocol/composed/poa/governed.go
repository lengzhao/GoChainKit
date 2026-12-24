// Election membership comes from the parent block’s state on this shard.
package poa

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// GovernedConfig holds the genesis member set (epoch 0).
type GovernedConfig struct {
	Members []valcap.Member `json:"members"`
}

// StateLedger is the read side Governed needs: blocks for their heights and
// the state after each block.
type StateLedger interface {
	core.ChainStore
	core.StateStore
}

// Governed implements validator.Provider from chain state: the set signing
// height h is the one shardcap.Governed.At(h) selects in the state after
// h−1, or the genesis set while no change was accepted. Historical blocks
// keep verifying with the set of their own parent's state.
type Governed struct {
	headerOnly bool // the neighbor verifier has no local execution state for this chain
	genesis    []valcap.Member
	gid        core.ID
	id         core.ID
	ledger     atomic.Pointer[StateLedger]

	mu    sync.Mutex
	cache map[core.ID]valcap.Set
}

// NewGoverned builds the provider; Bind attaches the ledger.
func NewGoverned(c GovernedConfig) (*Governed, error) {
	if e := shardcap.CheckCommittee(c.Members); e != nil {
		return nil, fmt.Errorf("governed validators: %w", e)
	}
	gid := shardcap.SetID(c.Members)
	h := sha256.Sum256(append([]byte("GoChainKit/validators/governed/v1\x00"), gid...))
	return &Governed{genesis: clone(c.Members), gid: gid, id: core.ID(string(h[:])), cache: map[core.ID]valcap.Set{}}, nil
}

// Identity commits to the governance rule and the genesis set.
func (g *Governed) Identity() core.ID { return g.id }

// Bind attaches the ledger the provider reads states from. A provider is
// bound once; genesis membership needs no ledger.
func (g *Governed) Bind(l StateLedger) error {
	if capability.IsNil(l) {
		return fmt.Errorf("governed validators: ledger required")
	}
	if g.ledger.CompareAndSwap(nil, &l) {
		return nil
	}
	// Value wrappers can contain slices, maps or interfaces with non-comparable
	// values. Reject a repeat binding when we cannot establish identity.
	if !reflect.ValueOf(l).Comparable() || *g.ledger.Load() != l {
		return fmt.Errorf("governed validators: already bound to another ledger")
	}
	return nil
}

type setKey struct{}

// WithSet supplies a header-only roster when no full local state view is in use (anchored at the
// requested block): the neighbor verifier checks a neighbor header against
// the set its header chain carries, without that neighbor's state.
func WithSet(ctx context.Context, members []valcap.Member) context.Context {
	return context.WithValue(ctx, setKey{}, members)
}

func pinned(ctx context.Context, anchor core.ID) (valcap.Set, bool) {
	ms, ok := ctx.Value(setKey{}).([]valcap.Member)
	if !ok {
		return valcap.Set{}, false
	}
	return valcap.Set{Anchor: anchor, ID: shardcap.SetID(ms), Members: clone(ms)}, true
}

// Members returns the set signing the block after parent.
func (g *Governed) Members(ctx context.Context, parent core.Block) (valcap.Set, error) {
	if e := ctx.Err(); e != nil {
		return valcap.Set{}, e
	}
	if capability.IsNil(parent) || parent.ID() == "" {
		return valcap.Set{}, fmt.Errorf("governed validators: parent required")
	}
	id := parent.ID()
	// Header-only pins must never replace a full execution view, including
	// the private reader used to reopen a finality ledger.
	if _, full := composed.History(ctx).(StateLedger); full && !g.headerOnly {
		return g.load(ctx, parent)
	}
	if s, ok := pinned(ctx, id); ok {
		return s, nil
	}
	g.mu.Lock()
	s, ok := g.cache[id]
	g.mu.Unlock()
	if ok {
		return copySet(s), nil
	}
	s, e := g.load(ctx, parent)
	if e != nil {
		return valcap.Set{}, e
	}
	g.mu.Lock()
	if len(g.cache) >= 4096 {
		clear(g.cache)
	}
	g.cache[id] = s
	g.mu.Unlock()
	return copySet(s), nil
}

func (g *Governed) load(ctx context.Context, parent core.Block) (valcap.Set, error) {
	genesis := valcap.Set{Anchor: parent.ID(), ID: g.gid, Members: clone(g.genesis)}
	env, e := composed.Unwrap(parent)
	if e == nil && env.Header.Height == 0 {
		return genesis, nil // genesis state holds no governed members
	}
	// Validations read through the view they run against (the store
	// validates its head while opening); everything else reads the ledger.
	var l StateLedger
	if h, ok := composed.History(ctx).(StateLedger); ok {
		l = h
	} else if lp := g.ledger.Load(); lp != nil {
		l = *lp
	} else {
		return valcap.Set{}, fmt.Errorf("governed validators: no ledger bound")
	}
	if e != nil {
		// An anchor named by ID only (finality votes): read its header.
		b, e := l.Block(ctx, parent.ID())
		if e != nil {
			return valcap.Set{}, fmt.Errorf("governed validators: anchor %x: %w", []byte(parent.ID()), e)
		}
		if capability.IsNil(b) || b.ID() != parent.ID() {
			return valcap.Set{}, fmt.Errorf("governed validators: anchor block identity mismatch")
		}
		if env, e = composed.Unwrap(b); e != nil {
			return valcap.Set{}, e
		}
		if env.Header.Height == 0 {
			return genesis, nil
		}
	}
	st, e := l.Snapshot(ctx, parent.ID())
	if e != nil {
		return valcap.Set{}, fmt.Errorf("governed validators: state of %x: %w", []byte(parent.ID()), e)
	}
	if capability.IsNil(st) {
		return valcap.Set{}, fmt.Errorf("governed validators: missing parent state")
	}
	gov, e := shardcap.ReadGoverned(ctx, func(ctx context.Context, k string) ([]byte, bool, error) {
		v, e := st.Get(ctx, []byte(k))
		// An absent key selects a different authority. A joined storage
		// fault must never be interpreted as that default.
		if replication.OnlyMissing(e) {
			return nil, false, nil
		}
		return v, e == nil, e
	})
	if e = errors.Join(e, st.Close()); e != nil {
		var local *replication.LocalServiceError
		if !core.PureCancellation(e) && !errors.As(e, &local) {
			e = &replication.LocalServiceError{Cause: e}
		}
		return valcap.Set{}, e
	}
	_, ms := gov.At(env.Header.Height + 1)
	if ms == nil {
		return genesis, nil
	}
	return valcap.Set{Anchor: parent.ID(), ID: shardcap.SetID(ms), Members: ms}, nil
}

func copySet(s valcap.Set) valcap.Set {
	s.Members = clone(s.Members)
	return s
}

// MembersBinding attaches a governed provider to the shard's ledger. It is
// assembled as a node resource so the graph constructs it; Start and Stop do
// nothing.
type MembersBinding struct{}

type LedgerBinder interface{ Bind(StateLedger) error }

// MembersBindingDeps names the provider and the ledger.
type MembersBindingDeps struct {
	Members LedgerBinder `json:"members"`
	Ledger  StateLedger  `json:"ledger"`
}

func NewMembersBinding(_ struct{}, d MembersBindingDeps) (*MembersBinding, error) {
	if capability.IsNil(d.Members) {
		return nil, fmt.Errorf("members binding: governed provider required")
	}
	return &MembersBinding{}, d.Members.Bind(d.Ledger)
}
func (*MembersBinding) Start(context.Context) error { return nil }
func (*MembersBinding) Stop(context.Context) error  { return nil }

var _ valcap.Provider = (*Governed)(nil)
