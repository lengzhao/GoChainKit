package storage

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
)

// Three ledgers with a two-slot delay. The test format has no native shard
// semantics, so record the immutable references by block ID in the fixture.
type linkedFormat struct {
	linearFormat
	id   uint64
	refs map[core.ID][]chaincap.BranchReference
}

func (p linkedFormat) BranchShard() uint64 { return p.id }
func (p linkedFormat) BranchReferences(b core.Block) ([]chaincap.BranchReference, error) {
	return p.refs[b.ID()], nil
}

type interruptGroup struct {
	*neighbor.Hub
	fail uint64
}
type interruptedLedger struct{ chaincap.LinkedLedger }

func (l interruptedLedger) Rewind(context.Context, chaincap.Rewind) error {
	return errors.New("power loss before rewind")
}
func (l interruptedLedger) ClearRewinds(context.Context) error {
	return errors.New("power loss before clear")
}
func (g interruptGroup) Join(ctx context.Context, l chaincap.LinkedLedger) (func(), error) {
	if g.fail == l.BranchShard() {
		l = interruptedLedger{l}
	}
	return g.Hub.Join(ctx, l)
}

func TestLinkedReorgRecovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  uint64
		final bool
	}{
		{name: "normal"},
		{name: "return"},
		{name: "return after restart"},
		{name: "late anchor"},
		{name: "nested restart", fail: 2},
		{name: "source committed", fail: 2},
		{name: "one rewind", fail: 3},
		{name: "before clear", fail: 1},
		{name: "finalized", final: true},
		{name: "upgrade"},
		{name: "genesis"},
		{name: "unavailable"},
		{name: "dependent winner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			dir := t.TempDir()
			var formats [4]linkedFormat
			var stores [4]*KVStore
			var hub *neighbor.Hub
			for i := 1; i <= 3; i++ {
				formats[i] = linkedFormat{linearFormat{testprotocol.New(fmt.Sprint(i))}, uint64(i), map[core.ID][]chaincap.BranchReference{}}
			}
			if tc.name == "late anchor" {
				g, _, err := formats[2].Genesis(ctx)
				if err != nil {
					t.Fatal(err)
				}
				parent, _, err := formats[1].Genesis(ctx)
				if err != nil {
					t.Fatal(err)
				}
				tx := testprotocol.Tx{Label: "expected-A1", Body: []byte("expected-A1")}
				draft, err := formats[1].Draft(ctx, parent, []core.Transaction{tx})
				if err != nil {
					t.Fatal(err)
				}
				result, err := (testprotocol.Executor{P: formats[1]}).Execute(ctx, nil, draft)
				if err != nil {
					t.Fatal(err)
				}
				anchor, err := formats[1].Finalize(ctx, draft, result)
				if err != nil {
					t.Fatal(err)
				}
				formats[2].refs[g.ID()] = []chaincap.BranchReference{{Shard: 1, Height: 1, ID: anchor.ID()}}
			}
			open := func(fail uint64, linked bool) {
				nested := tc.name == "nested restart" && fail == 0
				h, _ := neighbor.NewHub(struct{}{}, struct{}{})
				hub = h
				started := make(chan error, 3)
				for i := 1; i <= 3; i++ {
					if !nested || i != 3 {
						if _, err := h.Register(uint64(i), &neighbor.Local{}); err != nil {
							t.Fatal(err)
						}
					}
					p := formats[i]
					deps := KVDeps{
						Protocol: p,
						Policy:   heightPolicy{p: p.linearFormat, final: tc.final && i == 3},
						Backend:  testbackend.Bolt(t, filepath.Join(dir, fmt.Sprint(i))),
					}
					if linked {
						deps.Group = interruptGroup{h, fail}
					}
					s, err := NewKV(KVConfig{}, deps)
					if err != nil {
						t.Fatal(err)
					}
					stores[i] = s
					t.Cleanup(func() { s.Stop(context.Background()) })
				}
				if nested {
					h.ExpectShards([]uint64{3})
				}
				for i, s := range stores[1:] {
					if nested && i == 2 {
						select {
						case err := <-started:
							t.Fatalf("started before child joined: %v", err)
						case <-time.After(100 * time.Millisecond):
						}
						if _, err := h.Register(3, &neighbor.Local{}); err != nil {
							t.Fatal(err)
						}
					}
					go func() { started <- s.Start(ctx) }()
				}
				for range 3 {
					if err := <-started; err != nil {
						t.Fatal(err)
					}
				}
			}
			open(tc.fail, tc.name != "upgrade")
			head := func(i int) core.ID {
				v, err := stores[i].Head(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			add := func(i int, parent core.ID, label string, ref core.ID) (core.ID, error) {
				s, p := stores[i], formats[i]
				pb, err := s.Block(ctx, parent)
				if err != nil {
					t.Fatal(err)
				}
				draft, err := p.Draft(ctx, pb, []core.Transaction{testprotocol.Tx{Label: label, Body: []byte(label)}})
				if err != nil {
					t.Fatal(err)
				}
				snap, err := s.Snapshot(ctx, parent)
				if err != nil {
					t.Fatal(err)
				}
				r, err := (testprotocol.Executor{P: p}).Execute(ctx, snap, draft)
				snap.Close()
				if err != nil {
					t.Fatal(err)
				}
				b, err := p.Finalize(ctx, draft, r)
				if err != nil {
					t.Fatal(err)
				}
				r.BlockID = b.ID()
				if ref != "" {
					p.refs[b.ID()] = []chaincap.BranchReference{{Shard: uint64(i - 1), Height: b.(testprotocol.Frame).Revision - 2, ID: ref}}
				}
				if label == "winner" && tc.name == "dependent winner" {
					// The proposed tip would consume the very block being detached.
					p.refs[b.ID()] = []chaincap.BranchReference{{Shard: 2, Height: 3, ID: head(2)}}
				}
				if tc.name == "normal" && label == "replacement" {
					release, e := hub.BeginSeal(ctx, s.LedgerID(), parent, b)
					if e != nil {
						t.Fatal(e)
					}
					release()
				}
				_, err = s.Import(ctx, parent, b, r)
				return b.ID(), err
			}
			if tc.name == "late anchor" {
				g := head(1)
				if _, err := add(1, g, "wrong-A1", ""); !errors.Is(err, chaincap.ErrDependency) || head(1) != g {
					t.Fatalf("accepted conflicting anchor: %v", err)
				}
				if id, err := add(1, g, "expected-A1", ""); err != nil || head(1) != id {
					t.Fatalf("valid anchor rejected: %v", err)
				}
				return
			}
			var path [4][]core.ID
			for i := 1; i <= 3; i++ {
				path[i] = []core.ID{head(i)}
				if tc.name == "genesis" && i == 2 {
					// The child's activation is delayed; genesis itself binds A1.
					formats[i].refs[head(i)] = []chaincap.BranchReference{{Shard: 1, Height: 1, ID: path[1][1]}}
					break
				}
				for height := 1; height <= 2*i-1; height++ {
					var ref core.ID
					if i > 1 && height >= 2 {
						ref = path[i-1][height-2]
					}
					id, err := add(i, head(i), fmt.Sprintf("%d/%d", i, height), ref)
					if err != nil {
						t.Fatal(err)
					}
					path[i] = append(path[i], id)
				}
			}
			if tc.name == "unavailable" {
				if _, err := add(2, head(2), "waiting", "absent"); !errors.Is(err, chaincap.ErrDependency) || head(2) != path[2][3] {
					t.Fatalf("missing reference: %v", err)
				}
				return
			}
			if tc.name == "normal" {
				// This proposal was valid on the old history. Its parent survives,
				// but its neighbor reference will change before the next seal.
				old, err := stores[2].Block(ctx, path[2][3])
				if err != nil {
					t.Fatal(err)
				}
				if _, err = hub.BeginSeal(ctx, stores[2].LedgerID(), path[2][2], old); !errors.Is(err, core.ErrConflict) {
					t.Fatalf("stale parent: %v", err)
				}
			}
			fork, err := add(1, path[1][0], "fork", "")
			if err != nil {
				t.Fatal(err)
			}
			tip, err := add(1, fork, "winner", "")
			if tc.name == "genesis" {
				if !errors.Is(err, chaincap.ErrDependency) || head(1) != path[1][1] || head(2) != path[2][0] {
					t.Fatalf("genesis lost: %v", err)
				}
				return
			}
			if tc.final || tc.name == "dependent winner" {
				if !errors.Is(err, chaincap.ErrDependency) || head(1) != path[1][1] || head(2) != path[2][3] || head(3) != path[3][5] {
					t.Fatalf("unsafe switch: %v", err)
				}
				return
			}
			if tc.fail != 0 {
				if !errors.Is(err, core.ErrCommitUnknown) {
					t.Fatalf("expected interrupted commit: %v", err)
				}
				if _, e := stores[2].Head(ctx); !errors.Is(e, core.ErrCommitUnknown) {
					t.Fatal("partial view exposed")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.name == "return" || tc.name == "return after restart" {
				if tc.name == "return after restart" {
					for _, s := range stores[1:] {
						if err := s.Stop(ctx); err != nil {
							t.Fatal(err)
						}
					}
					open(0, true)
				}
				a2, err := add(1, path[1][1], "return2", "")
				if err != nil {
					t.Fatal(err)
				}
				a3, err := add(1, a2, "return3", "")
				if err != nil || head(1) != a3 {
					t.Fatal("source not restored", err)
				}
				check := func() {
					for i := 2; i <= 3; i++ {
						if head(i) != path[i][2*i-1] {
							t.Fatalf("shard %d did not reselect the restored branch", i)
						}
						label := fmt.Sprintf("%d/%d", i, 2*i-1)
						tx := testprotocol.Tx{Label: label, Body: []byte(label)}
						record, err := stores[i].Transaction(ctx, tx.ID())
						if err != nil || record.BlockID != head(i) {
							t.Fatalf("shard %d transaction index: %v", i, err)
						}
						if err := stores[i].VerifyAll(ctx); err != nil {
							t.Fatal(err)
						}
					}
				}
				check()
				for _, s := range stores[1:] {
					if err := s.Stop(ctx); err != nil {
						t.Fatal(err)
					}
				}
				open(0, true)
				check()
				return
			}
			for _, s := range stores[1:] {
				if err := s.Stop(ctx); err != nil {
					t.Fatal(err)
				}
			}
			open(0, true)
			if head(1) != tip || head(2) != path[2][2] || head(3) != path[3][4] {
				t.Fatal("wrong recovered prefix")
			}
			for i, s := range stores[1:] {
				label := fmt.Sprintf("%d/%d", i+1, 2*i+1)
				tx := testprotocol.Tx{Label: label, Body: []byte(label)}
				if _, err := s.Transaction(ctx, tx.ID()); !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("stale transaction %s: %v", label, err)
				}
				if err := s.VerifyAll(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if pending, err := (linkedLedger{stores[1], formats[1]}).PendingRewinds(ctx); err != nil || len(pending) != 0 {
				t.Fatalf("pending plan %v %v", pending, err)
			}
			old, err := stores[2].Block(ctx, path[2][3])
			if err != nil {
				t.Fatal(err)
			}
			if _, err = hub.BeginSeal(ctx, stores[2].LedgerID(), head(2), old); !errors.Is(err, chaincap.ErrDependency) {
				t.Fatalf("stale signature authorized: %v", err)
			}
			if _, err := add(2, path[2][3], "stale", tip); !errors.Is(err, chaincap.ErrDependency) {
				t.Fatalf("stale parent promoted: %v", err)
			}
			if _, err := add(2, head(2), "replacement", fork); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLinkedChildOpenFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	h, _ := neighbor.NewHub(struct{}{}, struct{}{})
	fail := h.ExpectShards([]uint64{2})
	p := linkedFormat{linearFormat: linearFormat{testprotocol.New("root")}, id: 1}
	s, err := NewKV(KVConfig{}, KVDeps{Protocol: p, Policy: heightPolicy{p: p.linearFormat}, Group: h, Backend: testbackend.Bolt(t, filepath.Join(t.TempDir(), "root"))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.Background())
	failed := errors.New("child ledger failed to open")
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	fail(failed)
	if err := <-done; !errors.Is(err, failed) {
		t.Fatalf("missing child failure: %v", err)
	}
}
