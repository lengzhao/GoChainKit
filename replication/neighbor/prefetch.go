package neighbor

import (
	"context"
	"errors"
	"time"

	"github.com/lengzhao/GoChainKit/core"
)

// Prefetch runs one round: for each neighbor it verifies new heads reported
// by providers and fetches the lists sent to Self for new canonical blocks,
// using the K-slot buffer so execution reads local data.
func (s *Sync) Prefetch(ctx context.Context) error {
	var first error
	for _, p := range s.set().list {
		if e := s.prefetch(ctx, p.Shard); localFault(e) || errors.Is(e, ErrSafetyHalt) {
			return e
		} else if first == nil {
			first = e
		}
	}
	return first
}

func (s *Sync) prefetch(ctx context.Context, shard uint64) error {
	head, e := s.Head(shard)
	if e != nil {
		return e
	}
	for i := 0; i < s.c.Batch; i++ {
		if e := s.Discover(ctx, shard, head.Height+1); e != nil {
			if localFault(e) || !errors.Is(e, ErrUnavailable) {
				return e
			}
			break // nothing higher yet; the answer still carried each head
		}
		if head, e = s.Head(shard); e != nil {
			return e
		}
	}
	// Walk back from the head to the newest canonical block with a cached
	// list; after a reorg this reaches the fork point.
	var todo []core.ID
	for h, n := head, 0; n < s.c.Batch; n++ {
		if h.Live[s.c.Self] {
			k := listKey{shard, h.ID, s.c.Self}
			if s.derived.has(k) {
				break
			}
			todo = append(todo, h.ID)
		}
		if h.Height == 0 {
			break
		}
		var ok bool
		if h, ok = s.header(shard, h.Parent); !ok {
			break
		}
	}
	for i := len(todo) - 1; i >= 0; i-- {
		if _, e := s.List(ctx, shard, todo[i]); e != nil {
			return e
		}
	}
	return nil
}

// Run prefetches every Interval until ctx ends. Unavailable data is retried
// on the next round; a safety halt or local service failure stops the loop.
func (s *Sync) Run(ctx context.Context) error {
	t := time.NewTicker(s.c.Interval)
	defer t.Stop()
	for {
		if e := s.Prefetch(ctx); localFault(e) || errors.Is(e, ErrSafetyHalt) {
			return e
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}
