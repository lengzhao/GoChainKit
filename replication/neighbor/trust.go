package neighbor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lengzhao/GoChainKit/core"
)

// ErrTrustConflict marks a reference a configured trusted full node
// contradicts: it reports another canonical block at that height. The
// reference stays unknown (ErrUnavailable) until the views agree again.
var ErrTrustConflict = fmt.Errorf("trusted full node disagrees: %w", ErrUnavailable)

// Trust is the local-verification mode (docs/sharding/verification-modes.md): the
// node executes only its own shard, keeps verified neighbor headers, members,
// references and messages, and asks every configured trusted full node for
// the canonical block at each height it depends on. A reference counts only
// when at least Quorum of them answer with the locally chosen block and none
// names another one; otherwise it stays unknown, which pauses every
// confirmation that depends on it. Finality additionally needs the locally
// verified evidence.
type Trust struct {
	Nodes  []Provider    // scoped to the shard each one serves
	Quorum int           // agreeing answers needed per shard; default 1, at most the nodes serving it
	TTL    time.Duration // how long a non-final confirmation is reused; default 2s
}

// TrustStats count trusted checks.
type TrustStats struct {
	Confirmed   uint64 `json:"confirmed"`   // checks a quorum of trusted nodes agreed with
	Unknown     uint64 `json:"unknown"`     // checks without a quorum of answers
	Conflicts   uint64 `json:"conflicts"`   // checks some trusted node contradicted
	Unreachable uint64 `json:"unreachable"` // trusted node requests that failed
	Last        string `json:"last,omitempty"`
}

type trustKey struct {
	shard, height uint64
}

type trusted struct {
	id core.ID
	at time.Time
}

// confirm checks that a quorum of the trusted nodes serving shard, and no
// other one, report id as their canonical block at height. Without trusted
// nodes (full verification) it is a no-op.
func (s *Sync) confirm(ctx context.Context, shard, height uint64, id core.ID) error {
	if len(s.trust.Nodes) == 0 {
		return nil
	}
	k := trustKey{shard, height}
	s.mu.Lock()
	t, ok := s.confirmed[k]
	final := s.set().chains[shard] != nil && s.set().chains[shard].finalized(id)
	s.mu.Unlock()
	if ok && t.id == id && (final || time.Since(t.at) < s.trust.TTL) {
		return nil
	}
	var asked, agreed, failed int
	var issue error
	for _, p := range s.trust.Nodes {
		if sp, ok := p.(scoped); ok && sp.shard != shard {
			continue
		}
		asked++
		rctx, cancel := context.WithTimeout(ctx, s.c.Timeout)
		c, e := p.Height(rctx, shard, height)
		cancel()
		switch {
		case e != nil:
			failed++
			issue = errors.Join(issue, fmt.Errorf("%w: trusted %s: %v", ErrUnavailable, p.Name(), e))
		case len(c.IDs) == 0:
			issue = errors.Join(issue, fmt.Errorf("%w: trusted %s has no shard %d block at %d", ErrUnavailable, p.Name(), shard, height))
		case !slices.Contains(c.IDs, id) || len(c.IDs) != 1:
			issue = errors.Join(issue, fmt.Errorf("%w: %s reports %x for shard %d height %d, local %x", ErrTrustConflict, p.Name(), c.IDs[0], shard, height, id))
		default:
			agreed++
		}
	}
	quorum := min(max(s.trust.Quorum, 1), max(asked, 1))
	if asked == 0 {
		issue = fmt.Errorf("%w: no trusted node serves shard %d", ErrUnavailable, shard)
	} else if agreed >= quorum && !errors.Is(issue, ErrTrustConflict) {
		issue = nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trustStats.Unreachable += uint64(failed)
	switch {
	case issue == nil:
		s.trustStats.Confirmed++
		s.confirmed[k] = trusted{id, time.Now()}
		return nil
	case errors.Is(issue, ErrTrustConflict):
		s.trustStats.Conflicts++
	default:
		s.trustStats.Unknown++
	}
	delete(s.confirmed, k)
	s.trustStats.Last = issue.Error()
	return issue // wraps ErrUnavailable: wait, never reject
}

// trustedFinal reports whether id's confirmation is cached (Finalized has no
// context to ask with; every reference is confirmed before it is used).
func (s *Sync) trustedFinal(shard uint64, id core.ID, height uint64) bool {
	if len(s.trust.Nodes) == 0 {
		return true
	}
	t, ok := s.confirmed[trustKey{shard, height}]
	return ok && t.id == id
}

// TrustStats returns the trusted-check counters.
func (s *Sync) TrustStats() TrustStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trustStats
}
