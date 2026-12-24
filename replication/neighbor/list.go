package neighbor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lengzhao/GoChainKit/core"
)

// List returns the verified complete list shard's block id sends to Self,
// from the cache or archive when its root still matches, otherwise fetched.
func (s *Sync) List(ctx context.Context, shard uint64, id core.ID) ([][]byte, error) {
	h, e := s.Header(ctx, shard, id)
	if e != nil {
		return nil, e
	}
	if !h.Live[s.c.Self] {
		if h.Height == 0 {
			return nil, nil // genesis sends no messages
		}
		return nil, fmt.Errorf("shard %d block %x commits no list to %d", shard, id, s.c.Self)
	}
	if s.c.hub != nil {
		l, err := s.c.hub.Lookup(shard)
		if err != nil {
			return nil, localLookupError(err)
		}
		items, hit, err := l.ExecutedOutput(ctx, h, s.c.Self)
		if err != nil {
			return nil, fmt.Errorf("local output: %w", localLookupError(err))
		}
		s.count(func(st *Stats) {
			if hit {
				st.Hits++
			} else {
				st.Misses++
			}
		})
		return items, nil
	}
	k := listKey{shard, id, s.c.Self}
	if cached, ok := s.derived.get(k); ok {
		s.count(func(st *Stats) { st.Hits++ })
		return cached, nil
	}
	if len(s.trust.Nodes) == 0 && len(s.sources()) == 0 {
		items, found, err := s.store.list(ctx, k)
		if err != nil {
			return nil, err
		}
		if found {
			if err = s.v.ValidateList(h, s.c.Self, items); err != nil {
				return nil, err
			}
			s.derived.put(k, items)
			s.count(func(st *Stats) { st.Hits++ })
			return items, nil
		}
	}
	s.count(func(st *Stats) { st.Misses++ })
	items, err := s.derivedList(ctx, h)
	if err == nil {
		err = s.store.putList(ctx, k, items)
	}
	if err == nil {
		s.derived.put(k, items)
	}
	return items, err
}

// OutboxLimits bounds one complete list. MaxItems is inclusive, including
// zero. MaxPages optionally imposes a tighter bound than one page per item.
type OutboxLimits struct {
	MaxItems uint64
	MaxPages uint32
}

// ReadOutbox assembles a single provider's pages. It checks framing, not
// authenticity: callers must verify the messages against their own evidence.
func ReadOutbox(ctx context.Context, p Provider, shard uint64, id core.ID, nextHop uint64, limits OutboxLimits) ([][]byte, error) {
	var items [][]byte
	var pages, count uint32
	for i := uint32(0); ; i++ {
		pg, err := p.Outbox(ctx, shard, id, nextHop, i)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			pages, count = pg.Pages, pg.Count
			if pages == 0 || pages > max(1, count) || (limits.MaxPages != 0 && pages > limits.MaxPages) || uint64(count) > limits.MaxItems {
				return nil, fmt.Errorf("%w: list of %d pages, %d items exceeds bounds", ErrProvider, pages, count)
			}
		}
		if pg.Block != id || pg.NextHop != nextHop || pg.Index != i || pg.Pages != pages || pg.Count != count {
			return nil, fmt.Errorf("%w: inconsistent page %d of block %x toward %d", ErrProvider, i, id, nextHop)
		}
		if (count > 0 && len(pg.Items) == 0) || uint64(len(items))+uint64(len(pg.Items)) > uint64(count) {
			return nil, fmt.Errorf("%w: invalid item count on page %d", ErrProvider, i)
		}
		items = append(items, pg.Items...)
		if i+1 == pages {
			break
		}
	}
	if uint32(len(items)) != count {
		return nil, fmt.Errorf("%w: list holds %d of %d items", ErrProvider, len(items), count)
	}
	return items, nil
}

func (s *Sync) fetchList(ctx context.Context, p Provider, h Header) ([][]byte, error) {
	items, err := ReadOutbox(ctx, p, h.Shard, h.ID, s.c.Self, OutboxLimits{MaxItems: uint64(s.c.MaxItems), MaxPages: s.c.MaxPages})
	if err != nil {
		return nil, err
	}
	e := s.v.ValidateList(h, s.c.Self, items)
	if e != nil {
		return nil, fmt.Errorf("%w: %v", ErrProvider, e)
	}

	return items, nil
}

// derivedList is used only for hash-reference blocks. Never accept an
// unauthenticated provider's list: a full node uses its own executed ledger,
// while a local verifier needs agreement from its configured full nodes.
func (s *Sync) derivedList(ctx context.Context, h Header) ([][]byte, error) {
	if h.Height == 0 {
		return nil, nil
	}
	if len(s.trust.Nodes) == 0 {
		return nil, fmt.Errorf("%w: no executing ledger for shard %d", ErrUnavailable, h.Shard)
	}
	if err := s.confirm(ctx, h.Shard, h.Height, h.ID); err != nil {
		return nil, err
	}
	var list [][]byte
	var asked, agreed int
	for _, p := range s.trust.Nodes {
		if sp, ok := p.(scoped); ok && sp.shard != h.Shard {
			continue
		}
		asked++
		sub, cancel := context.WithTimeout(ctx, s.c.Timeout)
		items, e := s.fetchList(sub, p, h)
		cancel()
		if e != nil {
			if errors.Is(e, ErrProvider) {
				s.fault(p)
			}
			continue
		}
		if agreed > 0 && !slices.EqualFunc(list, items, bytes.Equal) {
			return nil, ErrTrustConflict
		}
		list = items
		agreed++
	}
	if agreed < max(1, min(asked, s.trust.Quorum)) {
		return nil, ErrUnavailable
	}
	return list, nil
}
