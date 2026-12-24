package neighbor

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/core"
)

// replay re-verifies archived headers parent first.
func (s *Sync) replay(ctx context.Context, shard uint64) error {
	raws, e := s.store.headers(ctx, shard)
	if e != nil {
		return e
	}
	children := map[core.ID][][]byte{}
	for _, raw := range raws {
		_, p, e := s.v.Link(shard, raw)
		if e != nil {
			return fmt.Errorf("neighbor archive shard %d: %w", shard, e)
		}
		children[p] = append(children[p], raw)
	}
	queue := []core.ID{s.set().chains[shard].genesis.ID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, raw := range children[id] {
			h, e := s.verify(ctx, shard, raw, false)
			if e != nil {
				return fmt.Errorf("neighbor archive shard %d: %w", shard, e)
			}
			queue = append(queue, h.ID)
		}
	}
	return nil
}

// verify checks raw against its known parent and inserts it.
func (s *Sync) verify(ctx context.Context, shard uint64, raw []byte, archive bool) (Header, error) {
	hid, pid, e := s.v.Link(shard, raw)
	if e != nil {
		return Header{}, fmt.Errorf("%w: %v", ErrProvider, e)
	}
	s.mu.Lock()
	c := s.set().chains[shard]
	parent, ok := c.headers[pid]
	s.mu.Unlock()
	if !ok {
		return Header{}, fmt.Errorf("%w: parent %x of shard %d unknown", ErrUnavailable, pid, shard)
	}
	h, e := s.v.Verify(ctx, shard, raw, parent)
	if errors.Is(e, ErrUnavailable) {
		// Beyond the adopted topology horizon: not judged yet.
		return Header{}, e
	}
	if e != nil {
		return Header{}, fmt.Errorf("%w: %v", ErrProvider, e)
	}
	if h.Shard != shard || h.ID != hid || h.Parent != pid || h.Height != parent.Height+1 {
		return Header{}, fmt.Errorf("%w: verifier result does not extend its parent", ErrProvider)
	}
	h = h.Clone()
	h.Raw = bytes.Clone(raw)
	s.mu.Lock()
	old := c.head()
	moved, e := c.add(h)
	if moved && !c.descends(c.best, old) {
		s.stats.Reorgs++
	}
	s.mu.Unlock()
	if e != nil {
		if errors.Is(e, ErrSafetyHalt) {
			return Header{}, e
		}
		return Header{}, fmt.Errorf("%w: %v", ErrProvider, e)
	}
	if archive {
		if e := s.store.putHeader(ctx, h); e != nil {
			if s.c.hub != nil {
				e = localFailure(e)
			}
			return Header{}, e
		}
	}
	return h, nil
}

func (s *Sync) chain(shard uint64) (*chain, Peer, error) {
	c, ok := s.set().chains[shard]
	if !ok {
		return nil, Peer{}, fmt.Errorf("%w: shard %d is not a neighbor of %d (not adopted)", ErrUnavailable, shard, s.c.Self)
	}
	return c, s.set().peers[shard], nil
}

func (s *Sync) header(shard uint64, id core.ID) (Header, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.set().chains[shard].headers[id]
	return h, ok
}

// A local block read normally receives only an ID. Carry the requested
// height through Provider.Block so a miss can be checked even without a
// local link index. Zero means unknown (genesis is already in the archive).
type blockHeightHint struct{}

// fetchHeader makes id a verified header, fetching unknown ancestors from p.
func (s *Sync) fetchHeader(ctx context.Context, p Provider, shard uint64, id core.ID, height uint64) (Header, error) {
	var pending [][]byte
	want := id
	for {
		if h, ok := s.header(shard, want); ok {
			if len(pending) == 0 {
				return h, nil
			}
			break
		}
		if len(pending) == s.c.MaxAncestry {
			return Header{}, fmt.Errorf("%w: shard %d block %x is more than %d headers ahead", ErrUnavailable, shard, id, s.c.MaxAncestry)
		}
		readCtx := ctx
		if s.c.hub != nil {
			readCtx = context.WithValue(ctx, blockHeightHint{}, height)
		}
		raw, e := p.Block(readCtx, shard, want)
		if e != nil {
			return Header{}, e
		}
		got, pid, e := s.v.Link(shard, raw)
		if e != nil {
			return Header{}, fmt.Errorf("%w: %v", ErrProvider, e)
		}
		if got != want {
			return Header{}, fmt.Errorf("%w: served block %x for %x", ErrProvider, got, want)
		}
		pending = append(pending, raw)
		want = pid
		if height > 0 {
			height--
		}
	}
	var h Header
	for i := len(pending) - 1; i >= 0; i-- {
		var e error
		if h, e = s.verify(ctx, shard, pending[i], true); e != nil {
			return Header{}, e
		}
	}
	if h.ID != id {
		return Header{}, fmt.Errorf("%w: served block %x for %x", ErrProvider, h.ID, id)
	}
	return h, nil
}

// Header returns the verified header of shard id, fetching it if needed.
func (s *Sync) Header(ctx context.Context, shard uint64, id core.ID) (Header, error) {
	return s.headerAtSlot(ctx, shard, 0, id)
}

func (s *Sync) headerAtSlot(ctx context.Context, shard, slot uint64, id core.ID) (Header, error) {
	_, peer, e := s.chain(shard)
	if e != nil {
		return Header{}, e
	}
	var height uint64
	if slot >= peer.Activation {
		height = slot - peer.Activation
	}
	if h, ok := s.header(shard, id); ok {
		return h, nil
	}
	// Linked recovery holds the publication gate. Never fall back to a
	// network provider while validating a locally restored head.
	if s.c.hub != nil && ctx.Value(publishing{}) != nil {
		return s.fetchHeader(ctx, hubProvider{s.c.hub, shard}, shard, id, height)
	}
	var out Header
	e = s.try(ctx, func(ctx context.Context, p Provider) error {
		h, e := s.fetchHeader(ctx, p, shard, id, height)
		out = h
		return e
	})
	return out, e
}

// Discover asks providers for candidates at a local height of shard and
// verifies them by hash. It succeeds when at least one candidate verified.
func (s *Sync) Discover(ctx context.Context, shard uint64, height uint64) error {
	if _, _, e := s.chain(shard); e != nil {
		return e
	}
	return s.try(ctx, func(ctx context.Context, p Provider) error {
		cand, e := p.Height(ctx, shard, height)
		if e != nil {
			return e
		}
		if cand.Height != height {
			return fmt.Errorf("%w: answer for height %d, asked %d", ErrProvider, cand.Height, height)
		}
		first := fmt.Errorf("%w: shard %d has no candidate at height %d", ErrUnavailable, shard, height)
		ok := false
		for _, id := range cand.IDs[:min(len(cand.IDs), s.c.MaxCandidates)] {
			h, e := s.fetchHeader(ctx, p, shard, id, height)
			if e == nil && h.Height != height {
				e = fmt.Errorf("%w: candidate %x is at height %d, not %d", ErrProvider, id, h.Height, height)
			}
			if localFault(e) || errors.Is(e, ErrProvider) || errors.Is(e, ErrSafetyHalt) {
				return e
			}
			if e != nil {
				first = e
				continue
			}
			ok = true
		}
		// The provider's head reveals branches above or beside this height,
		// such as a higher-view rebuild that is shorter than the local head.
		if _, known := s.header(shard, cand.Head); cand.Head != "" && !known {
			if _, e := s.fetchHeader(ctx, p, shard, cand.Head, cand.HeadHeight); localFault(e) || errors.Is(e, ErrProvider) || errors.Is(e, ErrSafetyHalt) {
				return e
			}
		}
		if s.c.hub != nil {
			// Header score alone cannot account for an induced rewind.
			s.mu.Lock()
			c := s.set().chains[shard]
			if head, known := c.headers[cand.Head]; known && c.descends(head.ID, c.final) && c.best != head.ID {
				c.best, c.canon = head.ID, nil
			}
			s.mu.Unlock()
		}
		if !ok {
			return first
		}
		return nil
	})
}

// Head returns the local canonical head of shard.
func (s *Sync) Head(shard uint64) (Header, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, e := s.chain(shard)
	if e != nil {
		return Header{}, e
	}
	return c.head(), c.halted
}
