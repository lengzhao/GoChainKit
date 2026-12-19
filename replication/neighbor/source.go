package neighbor

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lengzhao/GoChainKit/core"
)

// Candidate answers a height query: block IDs the provider has at Height (its
// canonical one first, none above its head) and its head. It only guides
// discovery.
type Candidate struct {
	Height     uint64
	IDs        []core.ID
	Head       core.ID
	HeadHeight uint64
	Finalized  uint64
}

// Page is one page of the list block Block sends to NextHop. Every page of a
// list repeats Block, NextHop, Pages and Count; Index runs 0..Pages−1.
type Page struct {
	Block   core.ID
	NextHop uint64
	Index   uint32
	Pages   uint32
	Count   uint32
	Items   [][]byte
}

// Provider is one remote (or archive) source of neighbor data. Errors other
// than ErrProvider are treated as unavailability of that provider.
type Provider interface {
	Name() string
	Height(ctx context.Context, shard uint64, height uint64) (Candidate, error)
	Block(ctx context.Context, shard uint64, id core.ID) ([]byte, error)
	Outbox(ctx context.Context, shard uint64, id core.ID, nextHop uint64, page uint32) (Page, error)
}

type source struct {
	p      Provider
	faults uint64
}

// sources returns providers, fewest faults first.
func (s *Sync) sources() []Provider {
	s.mu.Lock()
	defer s.mu.Unlock()
	order := slices.Clone(s.srcs)
	slices.SortStableFunc(order, func(a, b source) int {
		switch {
		case a.faults < b.faults:
			return -1
		case a.faults > b.faults:
			return 1
		}
		return 0
	})
	out := make([]Provider, len(order))
	for i, o := range order {
		out[i] = o.p
	}
	return out
}

func (s *Sync) fault(p Provider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats.Faults++
	s.stats.ProviderFaults[p.Name()]++
	for i := range s.srcs {
		if s.srcs[i].p == p {
			s.srcs[i].faults++
		}
	}
}

// try runs fn against each provider until one succeeds. Provider faults
// demote that provider; everything else moves on to the next one.
func (s *Sync) try(ctx context.Context, fn func(context.Context, Provider) error) error {
	var last error = ErrUnavailable
	for _, p := range s.sources() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rctx, cancel := context.WithTimeout(ctx, s.c.Timeout)
		e := fn(rctx, p)
		cancel()
		if e == nil {
			return nil
		}
		if errors.Is(e, ErrSafetyHalt) {
			return e
		}
		if errors.Is(e, ErrProvider) {
			s.fault(p)
		}
		last = e
	}
	s.mu.Lock()
	s.stats.Unavailable++
	s.mu.Unlock()
	if errors.Is(last, ErrUnavailable) {
		return last
	}
	return fmt.Errorf("%w: %v", ErrUnavailable, last)
}
