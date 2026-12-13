package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/statetree"
)

// MigrationReport summarizes a conversion to the current format. Blocks and
// Nodes count converted states (format 2 only); Branches counts format-2/3/4
// branch records checked and dropped; Links counts branch link records.
type MigrationReport struct {
	From                           string
	Blocks, Branches, Nodes, Links int
}

// Migrate converts a format-2, 3 or 4 ledger database (src) into an empty
// destination (dst) in the current format, dispatching on the source format.
func Migrate(ctx context.Context, src, dst capstorage.Backend) (MigrationReport, error) {
	in, err := src.Open(ctx)
	if err != nil {
		return MigrationReport{}, err
	}
	var format []byte
	err = in.View(ctx, func(tx capstorage.Reader) error {
		var e error
		format, e = tx.Get("meta", []byte("format"))
		if e != nil {
			return fmt.Errorf("source is not a ledger database: %w", e)
		}
		return nil
	})
	if err = errors.Join(err, in.Close()); err != nil {
		return MigrationReport{}, err
	}
	switch string(format) {
	case "2":
		return MigrateFormat2(ctx, src, dst)
	case "3":
		return MigrateFormat3(ctx, src, dst)
	case "4":
		return MigrateFormat4(ctx, src, dst)
	case storageFormat:
		return MigrationReport{From: storageFormat}, fmt.Errorf("source is already format %s", storageFormat)
	}
	return MigrationReport{}, fmt.Errorf("unsupported source format %q", format)
}

// MigrateFormat3 converts a format-3 ledger into an empty destination in the
// current format: every record except the branch records is copied byte for
// byte; for branch ledgers the link and canonical height indexes are derived
// from the branch records and head (buildBranchIndex), and each branch record
// is checked against the kept records before it is dropped
// (checkDroppedBranches). Run VerifyAll (gochainkit-storage verify) on the
// result for the full policy-level audit.
func MigrateFormat3(ctx context.Context, src, dst capstorage.Backend) (MigrationReport, error) {
	return migrateCopy(ctx, src, dst, "3")
}

// MigrateFormat4 converts a format-4 ledger into an empty destination in the
// current format: every record except the branch records, including the link
// and canonical height indexes, is copied byte for byte, and each branch
// record is checked against the kept records before it is dropped. Run
// VerifyAll on the result.
func MigrateFormat4(ctx context.Context, src, dst capstorage.Backend) (MigrationReport, error) {
	return migrateCopy(ctx, src, dst, "4")
}

func migrateCopy(ctx context.Context, src, dst capstorage.Backend, from string) (MigrationReport, error) {
	report := MigrationReport{From: from}
	in, err := src.Open(ctx)
	if err != nil {
		return report, err
	}
	defer in.Close()
	out, err := dst.Open(ctx)
	if err != nil {
		return report, err
	}
	defer out.Close()
	var namespaces []string
	if err := in.View(ctx, func(tx capstorage.Reader) error {
		format, err := tx.Get("meta", []byte("format"))
		if err != nil {
			return fmt.Errorf("source is not a ledger database: %w", err)
		}
		if !bytes.Equal(format, []byte(from)) {
			return fmt.Errorf("source format %q is not %s", format, from)
		}
		namespaces, err = tx.Namespaces()
		return err
	}); err != nil {
		return report, err
	}
	if err := requireEmpty(ctx, out); err != nil {
		return report, err
	}
	err = out.Update(ctx, func(w capstorage.Writer) error {
		return in.View(ctx, func(r capstorage.Reader) error {
			stream, _ := r.(capstorage.StreamingReader)
			hasBranches := false
			for _, ns := range namespaces {
				if from == "3" && (ns == linksNS || ns == canonicalNS) {
					return fmt.Errorf("format-3 source has a %s namespace", ns)
				}
				if ns == "branches" {
					hasBranches = true
					continue
				}
				if err := w.CreateNamespace(ns); err != nil {
					return err
				}
				copyEntry := func(k, v []byte) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					if ns == "meta" && string(k) == "format" {
						return nil
					}
					if ns == linksNS {
						report.Links++
					}
					return w.Put(ns, k, v)
				}
				var e error
				if stream != nil {
					e = stream.StreamScan(ns, nil, copyEntry)
				} else {
					e = r.Scan(ns, nil, copyEntry)
				}
				if e != nil {
					return e
				}
			}
			if hasBranches {
				if from == "3" {
					n, err := buildBranchIndex(ctx, r, w)
					if err != nil {
						return err
					}
					report.Links = n
				} else {
					for _, ns := range []string{linksNS, canonicalNS} {
						if has, err := w.HasNamespace(ns); err != nil {
							return err
						} else if !has {
							return fmt.Errorf("format-4 branch ledger has no %s namespace", ns)
						}
					}
				}
				n, err := checkDroppedBranches(ctx, r, w)
				if err != nil {
					return err
				}
				report.Branches = n
			}
			return w.Put("meta", []byte("format"), []byte(storageFormat))
		})
	})
	return report, err
}

func requireEmpty(ctx context.Context, out capstorage.Database) error {
	return out.View(ctx, func(tx capstorage.Reader) error {
		names, err := tx.Namespaces()
		if err == nil && len(names) != 0 {
			err = fmt.Errorf("destination database is not empty")
		}
		return err
	})
}

// MigrateFormat2 converts a format-2 ledger database (src) into an empty
// destination (dst) in the current format (the format-3 state tree, the
// format-4 branch index, no format-5 branch records). It needs no protocol:
// block, index, root and result records are copied byte for byte; each
// block's full state snapshot becomes a state-tree root, and branch records
// are checked against the kept records and dropped.
//
// Every converted state is checked before it is written: the tree must verify
// and hold exactly the snapshot's entries. Protocol commitments ("roots") are
// copied unchanged, so they stay valid by construction; run VerifyAll on the
// result (gochainkit-storage verify) for a protocol-level audit.
func MigrateFormat2(ctx context.Context, src, dst capstorage.Backend) (MigrationReport, error) {
	report := MigrationReport{From: "2"}
	in, err := src.Open(ctx)
	if err != nil {
		return report, err
	}
	defer in.Close()
	out, err := dst.Open(ctx)
	if err != nil {
		return report, err
	}
	defer out.Close()

	var namespaces []string
	if err := in.View(ctx, func(tx capstorage.Reader) error {
		format, err := tx.Get("meta", []byte("format"))
		if err != nil {
			return fmt.Errorf("source is not a ledger database: %w", err)
		}
		if !bytes.Equal(format, []byte("2")) {
			return fmt.Errorf("source format %q is not 2", format)
		}
		namespaces, err = tx.Namespaces()
		return err
	}); err != nil {
		return report, err
	}
	if err := requireEmpty(ctx, out); err != nil {
		return report, err
	}

	// 1. Copy every record except states and branches verbatim.
	if err := out.Update(ctx, func(w capstorage.Writer) error {
		for _, ns := range append(namespaces, "nodes", "stateRoots") {
			if ns == "states" || ns == "branches" || ns == linksNS || ns == canonicalNS {
				continue
			}
			if has, err := w.HasNamespace(ns); err != nil {
				return err
			} else if !has {
				if err := w.CreateNamespace(ns); err != nil {
					return err
				}
			}
		}
		return in.View(ctx, func(r capstorage.Reader) error {
			for _, ns := range namespaces {
				if ns == "states" || ns == "branches" || ns == linksNS || ns == canonicalNS {
					continue
				}
				if err := r.Scan(ns, nil, func(k, v []byte) error {
					if ns == "meta" && string(k) == "format" {
						return nil
					}
					return w.Put(ns, k, v)
				}); err != nil {
					return err
				}
			}
			return nil
		})
	}); err != nil {
		return report, err
	}

	// 2. Convert each block's snapshot into a tree, one transaction per block.
	var ids []core.ID
	if err := in.View(ctx, func(r capstorage.Reader) error {
		return r.Scan("states", nil, func(k, _ []byte) error {
			ids = append(ids, core.ID(k))
			return nil
		})
	}); err != nil {
		return report, err
	}
	written := map[statetree.NodeID]bool{}
	trees := map[core.ID]statetree.NodeID{}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		var state map[string][]byte
		if err := in.View(ctx, func(r capstorage.Reader) error { return get(r, "states", []byte(id), &state) }); err != nil {
			return report, err
		}
		tree, nodes, err := statetree.Apply(ctx, statetree.MapStore{}, statetree.EmptyRoot, state, nil)
		if err != nil {
			return report, err
		}
		if err := checkConverted(ctx, nodes, tree, state); err != nil {
			return report, fmt.Errorf("block %x: %w", []byte(id), err)
		}
		if err := out.Update(ctx, func(w capstorage.Writer) error {
			for nid, enc := range nodes {
				if written[nid] {
					continue
				}
				if err := w.Put("nodes", nid[:], enc); err != nil {
					return err
				}
			}
			return put(w, "stateRoots", []byte(id), tree)
		}); err != nil {
			return report, err
		}
		for nid := range nodes {
			if !written[nid] {
				written[nid] = true
				report.Nodes++
			}
		}
		trees[id] = tree
		report.Blocks++
	}

	// 3. Derive the branch index from the source branch records, check each
	// record against the converted records, then mark the current format.
	// Branch records are not copied (format 5).
	hasBranches := false
	for _, ns := range namespaces {
		hasBranches = hasBranches || ns == "branches"
	}
	return report, out.Update(ctx, func(w capstorage.Writer) error {
		if hasBranches {
			if err := in.View(ctx, func(r capstorage.Reader) error {
				// gob matches fields by name: the legacy State field is skipped.
				n, err := buildBranchIndex(ctx, r, w)
				if err != nil {
					return err
				}
				report.Links = n
				report.Branches, err = checkDroppedBranches(ctx, r, w)
				return err
			}); err != nil {
				return err
			}
		}
		return w.Put("meta", []byte("format"), []byte(storageFormat))
	})
}

// checkConverted proves the tree holds exactly the snapshot's entries.
func checkConverted(ctx context.Context, nodes map[statetree.NodeID][]byte, tree statetree.NodeID, state map[string][]byte) error {
	store := statetree.MapStore(nodes)
	if _, entries, err := statetree.Verify(ctx, store, tree); err != nil {
		return err
	} else if entries != len(state) {
		return fmt.Errorf("converted state has %d entries, snapshot %d", entries, len(state))
	}
	return statetree.Scan(ctx, store, tree, nil, func(k, v []byte) error {
		want, ok := state[string(k)]
		if !ok || !bytes.Equal(v, want) {
			return errors.New("converted state differs from snapshot")
		}
		return nil
	})
}
