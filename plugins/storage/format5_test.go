package storage

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
)

// sideLedger builds a branch ledger with a main chain of 4 and a side branch
// x off ids[2]; returns the ledger, its main IDs and the side tip.
func sideLedger(t *testing.T, path string) (*KVStore, consensuscap.WorkProtocol, []core.ID, core.ID) {
	t.Helper()
	ctx := context.Background()
	s, p := powLedger(t, path)
	ids := powChain(t, p, s, 4)
	x, xr := powChild(t, p, s, ids[2], 3, "x")
	if _, err := s.Import(ctx, ids[2], x, xr); err != nil {
		t.Fatal(err)
	}
	return s, p, ids, x.ID()
}

// Format 5 stores no branch record: a fresh branch ledger has no "branches"
// namespace, a format-5 file that has one is refused, and format 4 needs
// migration.
func TestFormat5HasNoBranchRecords(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "l.db")
	s, p, _, _ := sideLedger(t, path)
	if err := s.view(ctx, func(tx capstorage.Reader) error {
		if has, err := tx.HasNamespace("branches"); err != nil || has {
			t.Fatal("format 5 created branch records", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dir, "v4.db")
	toFormat4(t, s, testbackend.Bolt(t, legacy))
	s.Stop(ctx)
	refused, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, legacy), Protocol: p})
	if err := refused.Start(ctx); err != ErrNeedsMigration {
		t.Fatal("format 4 accepted:", err)
	}
	// A format-5 marker on a file that still has branch records is refused.
	db, _ := testbackend.Bolt(t, legacy).Open(ctx)
	db.Update(ctx, func(w capstorage.Writer) error { return w.Put("meta", []byte("format"), []byte(storageFormat)) })
	db.Close()
	refused, _ = NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, legacy), Protocol: p})
	if err := refused.Start(ctx); err == nil {
		refused.Stop(ctx)
		t.Fatal("format 5 with branch records accepted")
	}
}

func TestMigrateFormat4(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, p, ids, side := sideLedger(t, filepath.Join(dir, "orig.db"))
	want := map[string]map[string][]byte{}
	s.view(ctx, func(r capstorage.Reader) error { want = dumpNamespaces(t, r); return nil })
	legacy := filepath.Join(dir, "v4.db")
	toFormat4(t, s, testbackend.Bolt(t, legacy))
	s.Stop(ctx)
	migrated := filepath.Join(dir, "v5.db")
	report, err := Migrate(ctx, testbackend.Bolt(t, legacy), testbackend.Bolt(t, migrated))
	if err != nil {
		t.Fatal(err)
	}
	if report.From != "4" || report.Branches != 6 || report.Links != 6 {
		t.Fatalf("%+v", report)
	}
	m, _ := NewKV(KVConfig{FullBranchCheck: true}, KVDeps{Backend: testbackend.Bolt(t, migrated), Protocol: p})
	if err := m.Start(ctx); err != nil {
		t.Fatal("migrated ledger refused:", err)
	}
	defer m.Stop(ctx)
	if err := m.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
	// The migrated file holds exactly the records of a native format-5 ledger.
	m.view(ctx, func(r capstorage.Reader) error {
		got := dumpNamespaces(t, r)
		if len(got) != len(want) {
			t.Fatalf("namespaces %d, want %d", len(got), len(want))
		}
		for ns, entries := range want {
			for k, v := range entries {
				if !bytes.Equal(got[ns][k], v) {
					t.Fatalf("%s/%x differs after migration", ns, k)
				}
			}
			if len(got[ns]) != len(entries) {
				t.Fatalf("%s has %d entries, want %d", ns, len(got[ns]), len(entries))
			}
		}
		return nil
	})
	// The side branch still overtakes after migration.
	parent := side
	for h := 4; h <= 5; h++ {
		blk, r := powChild(t, p, m, parent, uint64(h), "x")
		if _, err := m.Import(ctx, parent, blk, r); err != nil {
			t.Fatal(err)
		}
		parent = blk.ID()
	}
	if head, _ := m.Head(ctx); head != parent || head == ids[4] {
		t.Fatal("reorg after migration failed")
	}
}

// A branch record that disagrees with the kept records stops the migration
// and the snapshot upgrade: dropping it must not lose information.
func TestDroppedBranchRecordsAreChecked(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, p, ids, _ := sideLedger(t, filepath.Join(dir, "orig.db"))
	legacy := filepath.Join(dir, "v4.db")
	toFormat4(t, s, testbackend.Bolt(t, legacy))
	s.Stop(ctx)
	db, _ := testbackend.Bolt(t, legacy).Open(ctx)
	var snap bytes.Buffer
	writeSnapshot(t, db, "4", &snap)
	if err := db.Update(ctx, func(w capstorage.Writer) error {
		var r core.ExecutionResult
		if err := get(w, "results", []byte(ids[3]), &r); err != nil {
			return err
		}
		r.Writes["forged"] = []byte{1}
		return put(w, "results", []byte(ids[3]), r)
	}); err != nil {
		t.Fatal(err)
	}
	var bad bytes.Buffer
	writeSnapshot(t, db, "4", &bad)
	db.Close()
	if _, err := Migrate(ctx, testbackend.Bolt(t, legacy), testbackend.Bolt(t, filepath.Join(dir, "v5.db"))); err == nil {
		t.Fatal("migration dropped a disagreeing branch record")
	}
	if err := RestoreSnapshot(ctx, &bad, filepath.Join(dir, "bad.db"), KVDeps{Protocol: p}); err == nil {
		t.Fatal("snapshot upgrade dropped a disagreeing branch record")
	}
	// The intact format-4 snapshot is upgraded and audited.
	restored := filepath.Join(dir, "restored.db")
	if err := RestoreSnapshot(ctx, &snap, restored, KVDeps{Protocol: p}); err != nil {
		t.Fatal(err)
	}
	r, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, restored), Protocol: p})
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer r.Stop(ctx)
	if head, _ := r.Head(ctx); head != ids[4] {
		t.Fatal("head changed")
	}
	r.view(ctx, func(tx capstorage.Reader) error {
		if has, _ := tx.HasNamespace("branches"); has {
			t.Fatal("restored format-4 snapshot kept branch records")
		}
		return nil
	})
}

// AncestorAt answers from the anchor, never the head: canonical and side
// anchors give the parent-walk answer before and after a reorg.
func TestAncestorAtFollowsAnchor(t *testing.T) {
	ctx := context.Background()
	s, p := powLedger(t, filepath.Join(t.TempDir(), "l.db"))
	defer s.Stop(ctx)
	ids := powChain(t, p, s, 8)
	var side []core.ID
	parent := ids[5]
	for h := 6; h <= 8; h++ {
		b, r := powChild(t, p, s, parent, uint64(h), "side")
		if _, err := s.Import(ctx, parent, b, r); err != nil {
			t.Fatal(err)
		}
		parent = b.ID()
		side = append(side, parent)
	}
	walk := func(anchor core.ID, h uint64) core.ID {
		t.Helper()
		for {
			l, err := s.loadLink(ctx, anchor)
			if err != nil {
				t.Fatal(err)
			}
			if l.Height == h {
				return anchor
			}
			anchor = l.Parent
		}
	}
	check := func() {
		t.Helper()
		for _, anchor := range append(append([]core.ID{}, ids...), side...) {
			top, err := s.LedgerHeight(ctx, anchor)
			if err != nil {
				t.Fatal(err)
			}
			for h := uint64(0); h <= top; h++ {
				got, err := s.AncestorAt(ctx, anchor, h)
				if err != nil || got != walk(anchor, h) {
					t.Fatalf("AncestorAt(%x, %d) = %x, %v", anchor, h, got, err)
				}
			}
			if _, err := s.AncestorAt(ctx, anchor, top+1); err != core.ErrNotFound {
				t.Fatal("above anchor:", err)
			}
		}
	}
	check()
	// Overtake with the side branch, then check again.
	b, r := powChild(t, p, s, parent, 9, "side")
	if _, err := s.Import(ctx, parent, b, r); err != nil {
		t.Fatal(err)
	}
	if head, _ := s.Head(ctx); head != b.ID() {
		t.Fatal("no reorg")
	}
	side = append(side, b.ID())
	check()
	if _, err := s.AncestorAt(ctx, "unknown", 0); err != core.ErrNotFound {
		t.Fatal(err)
	}
}

func TestMigrateFormat4LinearLedger(t *testing.T) {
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
	if _, err := s.AncestorAt(ctx, b.ID(), 0); err == nil {
		t.Fatal("linear ledger claims a height index")
	}
	legacy := filepath.Join(dir, "v4.db")
	toFormat4(t, s, testbackend.Bolt(t, legacy))
	s.Stop(ctx)
	migrated := filepath.Join(dir, "v5.db")
	if report, err := Migrate(ctx, testbackend.Bolt(t, legacy), testbackend.Bolt(t, migrated)); err != nil || report.From != "4" || report.Branches != 0 || report.Links != 0 {
		t.Fatal(report, err)
	}
	m, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, migrated), Protocol: p})
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Stop(ctx)
	if h, _ := m.Head(ctx); h != b.ID() {
		t.Fatal("head changed")
	}
	if err := m.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
}
