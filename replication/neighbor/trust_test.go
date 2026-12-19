package neighbor

import (
	"context"
	"errors"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

// trustFixture: neighbor data from one provider, references checked against
// two trusted full nodes serving the same chain.
func trustFixture(t *testing.T) (*fixture, *Sync, [2]*node) {
	t.Helper()
	f := newFixture(6)
	tr := [2]*node{f.honest("full-1"), f.honest("full-2")}
	f.cfg.Trust = Trust{Nodes: []Provider{tr[0], tr[1]}}
	return f, f.sync(t, nil, f.honest("data")), tr
}

func TestTrustedNodesConfirmReferences(t *testing.T) {
	f, s, _ := trustFixture(t)
	ctx := context.Background()
	in, e := s.Inputs(ctx, 4)
	if e != nil || in[0].Block != f.a.canon[1] || len(in[0].Items) != 3 {
		t.Fatalf("slot 4: %+v %v", in, e)
	}
	if e := s.VerifyReference(ctx, nbr, 2, f.a.canon[2], f.a.canon[1]); e != nil {
		t.Fatal(e)
	}
	if st := s.TrustStats(); st.Confirmed == 0 || st.Conflicts != 0 || st.Unknown != 0 {
		t.Fatalf("stats %+v", st)
	}
}

func TestTrustedConflictLeavesReferenceUnknown(t *testing.T) {
	f, s, tr := trustFixture(t)
	ctx := context.Background()
	// full-2 reports another canonical block at every height.
	tr[1].height = func(c *Candidate) {
		if len(c.IDs) > 0 {
			c.IDs = []core.ID{"another-branch"}
		}
	}
	_, e := s.Inputs(ctx, 4)
	if !errors.Is(e, ErrUnavailable) || !errors.Is(e, ErrTrustConflict) {
		t.Fatalf("conflict not reported as unknown: %v", e)
	}
	if e := s.VerifyReference(ctx, nbr, 1, f.a.canon[1], f.a.canon[0]); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("verify under conflict: %v", e)
	}
	if st := s.TrustStats(); st.Conflicts < 2 || st.Last == "" {
		t.Fatalf("stats %+v", st)
	}
	// Agreement again: the same reference resolves.
	tr[1].height = nil
	if _, e := s.Inputs(ctx, 4); e != nil {
		t.Fatal(e)
	}
}

// One reachable trusted node suffices by default; a quorum of 2 needs both,
// and with every trusted node down the reference is unknown.
func TestUnreachableTrustedNodes(t *testing.T) {
	f, s, tr := trustFixture(t)
	ctx := context.Background()
	tr[0].down = true
	if in, e := s.Inputs(ctx, 4); e != nil || in[0].Block != f.a.canon[1] {
		t.Fatal("one of two trusted nodes down:", in, e)
	}
	tr[1].down = true
	s.mu.Lock()
	clear(s.confirmed)
	s.mu.Unlock()
	if _, e := s.Inputs(ctx, 4); !errors.Is(e, ErrUnavailable) || errors.Is(e, ErrTrustConflict) {
		t.Fatalf("every trusted node down: %v", e)
	}
	if st := s.TrustStats(); st.Unknown == 0 || st.Unreachable < 3 {
		t.Fatalf("stats %+v", st)
	}
	f.cfg.Trust.Quorum = 2
	tr[1].down = false
	s = f.sync(t, nil, f.honest("data"))
	if _, e := s.Inputs(ctx, 4); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("quorum 2 with one trusted node: %v", e)
	}
	tr[0].down = false
	if _, e := s.Inputs(ctx, 4); e != nil {
		t.Fatal("quorum 2 with both:", e)
	}
}

// Finality needs the locally verified certificate and, in local mode, the
// trusted confirmation of that block.
func TestTrustedFinality(t *testing.T) {
	ctx := context.Background()
	for _, trusted := range []bool{false, true} {
		f := newFixture(3)
		f.a.add(f.a.canon[3], msgs(4), blockOpt{fin: f.a.canon[2], finHeight: 2, canonical: true})
		if !trusted {
			f.cfg.Trust.Nodes = []Provider{}
		}
		if trusted {
			f.cfg.Trust = Trust{Nodes: []Provider{f.honest("full")}}
		}
		s := f.sync(t, nil, f.honest("data"))
		if e := s.Discover(ctx, nbr, 4); e != nil {
			t.Fatal(e)
		}
		if got := s.Finalized(nbr, f.a.canon[2]); got == trusted {
			t.Fatalf("trusted=%v: finalized before confirmation = %v", trusted, got)
		}
		if e := s.VerifyReference(ctx, nbr, 2, f.a.canon[2], f.a.canon[1]); e != nil {
			t.Fatal(e)
		}
		if !s.Finalized(nbr, f.a.canon[2]) || s.Finalized(nbr, f.a.canon[3]) {
			t.Fatalf("trusted=%v: finality after confirmation", trusted)
		}
	}
}
