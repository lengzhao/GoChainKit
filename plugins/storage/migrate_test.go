package storage

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
)

// Field names match the format-2 records; gob encodes by field name.
type legacyPrepared struct {
	Result       core.ExecutionResult
	ID           core.ID
	Block        []byte
	State        map[string][]byte
	Root         core.Commitment
	Transactions map[core.ID]storedTransaction
	Receipts     map[core.ID]core.Receipt
}
type legacyBranch struct {
	Parent    core.ID
	Score     []byte
	Finalized core.ID
	Prepared  legacyPrepared
}

// downgrade rewrites a current ledger as the format-2 layout: full state per
// block in "states", state embedded in branch records, no tree namespaces.
func downgrade(t *testing.T, s *KVStore, dst capstorage.Backend) {
	t.Helper()
	ctx := context.Background()
	out, err := dst.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	states := map[core.ID]map[string][]byte{}
	var ids []core.ID
	s.db.View(ctx, func(r capstorage.Reader) error {
		return r.Scan("blocks", nil, func(k, _ []byte) error { ids = append(ids, core.ID(k)); return nil })
	})
	for _, id := range ids {
		snap, err := s.Snapshot(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if states[id], err = core.ReadState(ctx, snap); err != nil {
			t.Fatal(err)
		}
	}
	err = out.Update(ctx, func(w capstorage.Writer) error {
		return s.db.View(ctx, func(r capstorage.Reader) error {
			names, err := r.Namespaces()
			if err != nil {
				return err
			}
			for _, ns := range names {
				if ns == "nodes" || ns == "stateRoots" || ns == linksNS || ns == canonicalNS {
					continue
				}
				if err := w.CreateNamespace(ns); err != nil {
					return err
				}
				if err := r.Scan(ns, nil, func(k, v []byte) error {
					return w.Put(ns, k, v)
				}); err != nil {
					return err
				}
			}
			if branches := legacyBranches(t, s); branches != nil {
				if err := w.CreateNamespace("branches"); err != nil {
					return err
				}
				for k, v := range branches {
					var n legacyBranch
					if err := decodeGob(v, &n); err != nil {
						return err
					}
					n.Prepared.State = states[core.ID(k)]
					if err := put(w, "branches", []byte(k), n); err != nil {
						return err
					}
				}
			}
			if err := w.CreateNamespace("states"); err != nil {
				return err
			}
			for id, st := range states {
				if err := put(w, "states", []byte(id), st); err != nil {
					return err
				}
			}
			return w.Put("meta", []byte("format"), []byte("2"))
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMigrateFormat2BranchLedger(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, p := powLedger(t, filepath.Join(dir, "orig.db"))
	g, _ := s.Head(ctx)
	// Main chain a-b plus a side branch x off genesis: forks, reorg history
	// and shared transactions all exist in the source.
	a, ar := powChild(t, p, s, g, 1, "a")
	if _, err := s.Import(ctx, g, a, ar); err != nil {
		t.Fatal(err)
	}
	x, xr := powChild(t, p, s, g, 1, "x")
	if _, err := s.Import(ctx, g, x, xr); err != nil {
		t.Fatal(err)
	}
	b, br := powChild(t, p, s, a.ID(), 2, "b")
	if _, err := s.Import(ctx, a.ID(), b, br); err != nil {
		t.Fatal(err)
	}
	want := map[core.ID]map[string][]byte{}
	for _, id := range []core.ID{g, a.ID(), x.ID(), b.ID()} {
		snap, _ := s.Snapshot(ctx, id)
		want[id], _ = core.ReadState(ctx, snap)
	}
	legacyPath := filepath.Join(dir, "legacy.db")
	downgrade(t, s, testbackend.Bolt(t, legacyPath))
	s.Stop(ctx)

	// The legacy file is refused until migrated.
	refused, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, legacyPath), Protocol: p})
	if err := refused.Start(ctx); err != ErrNeedsMigration {
		t.Fatal("format 2 accepted:", err)
	}

	migratedPath := filepath.Join(dir, "migrated.db")
	report, err := MigrateFormat2(ctx, testbackend.Bolt(t, legacyPath), testbackend.Bolt(t, migratedPath))
	if err != nil {
		t.Fatal(err)
	}
	if report.Blocks != 4 || report.Branches != 4 || report.Nodes == 0 || report.Links != 4 {
		t.Fatalf("%+v", report)
	}
	m, err := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, migratedPath), Protocol: p})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal("migrated ledger refused:", err)
	}
	defer m.Stop(ctx)
	if head, _ := m.Head(ctx); head != b.ID() {
		t.Fatal("head changed", head)
	}
	if err := m.VerifyAll(ctx); err != nil {
		t.Fatal("migrated ledger fails full audit:", err)
	}
	for id, state := range want {
		snap, err := m.Snapshot(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := core.ReadState(ctx, snap)
		if !reflect.DeepEqual(normalize(got), normalize(state)) {
			t.Fatalf("state of %x differs after migration", []byte(id))
		}
	}
	// The migrated ledger keeps working: extend the side branch into a reorg.
	y, yr := powChild(t, p, m, x.ID(), 2, "y")
	if _, err := m.Import(ctx, x.ID(), y, yr); err != nil {
		t.Fatal(err)
	}
	z, zr := powChild(t, p, m, y.ID(), 3, "z")
	if change, err := m.Import(ctx, y.ID(), z, zr); err != nil || change.NewHead != z.ID() {
		t.Fatal("reorg after migration:", change, err)
	}
	// A second migration into a non-empty destination, or of a format-3
	// source, is refused.
	if _, err := MigrateFormat2(ctx, testbackend.Bolt(t, legacyPath), testbackend.Bolt(t, migratedPath)); err == nil {
		t.Fatal("migrated into non-empty destination")
	}
}

func normalize(m map[string][]byte) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = string(v)
	}
	return out
}

func TestMigrateFormat2LinearLedger(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	p := mustProtocol("dev")
	s, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, filepath.Join(dir, "orig.db")), Protocol: p})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	parent, b, r := candidate(t, s)
	if err := s.Commit(ctx, parent, b, r); err != nil {
		t.Fatal(err)
	}
	head, _ := s.Head(ctx)
	legacy := filepath.Join(dir, "legacy.db")
	downgrade(t, s, testbackend.Bolt(t, legacy))
	s.Stop(ctx)
	migrated := filepath.Join(dir, "migrated.db")
	if _, err := MigrateFormat2(ctx, testbackend.Bolt(t, legacy), testbackend.Bolt(t, migrated)); err != nil {
		t.Fatal(err)
	}
	m, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, migrated), Protocol: p})
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Stop(ctx)
	if h, _ := m.Head(ctx); h != head {
		t.Fatal("head changed")
	}
	if err := m.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
	if tx, err := m.Transaction(ctx, r.Receipts[0].TransactionID); err != nil || tx.BlockID != b.ID() {
		t.Fatal("confirmed transaction lost:", err)
	}
}
