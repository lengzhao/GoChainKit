package neighbor

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// Candidate adds the HTTP wire encoding to a local height result.
type Candidate shardcap.NeighborCandidate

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

func localFault(err error) bool {
	var fault *replication.LocalServiceError
	return errors.As(err, &fault)
}

// try runs fn against each provider until one succeeds. Provider faults
// demote that provider. A local service fault cannot be retried remotely.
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
		if localFault(e) || errors.Is(e, ErrSafetyHalt) || s.c.hub != nil && core.PureCancellation(e) {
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
