package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/statetree"
)

// MigrationReport summarizes a conversion to the current format. Blocks and
// Nodes count converted states (format 2 only); Links counts derived branch
// index records (format 4).
type MigrationReport struct {
	From                           string
	Blocks, Branches, Nodes, Links int
}

// Migrate converts a format-2 or format-3 ledger database (src) into an empty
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
	case storageFormat:
		return MigrationReport{From: storageFormat}, fmt.Errorf("source is already format %s", storageFormat)
	}
	return MigrationReport{}, fmt.Errorf("unsupported source format %q", format)
}

// MigrateFormat3 converts a format-3 ledger into an empty destination in
// format 4: every record is copied byte for byte and, for branch ledgers, the
// link and canonical height indexes are derived from the branch records and
// head (buildBranchIndex). Run VerifyAll (gochainkit-storage verify) on the
// result for the full policy-level audit.
func MigrateFormat3(ctx context.Context, src, dst capstorage.Backend) (MigrationReport, error) {
	report := MigrationReport{From: "3"}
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
		if !bytes.Equal(format, []byte("3")) {
			return fmt.Errorf("source format %q is not 3", format)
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
		if err := in.View(ctx, func(r capstorage.Reader) error {
			stream, _ := r.(capstorage.StreamingReader)
			for _, ns := range namespaces {
				if ns == linksNS || ns == canonicalNS {
					return fmt.Errorf("format-3 source has a %s namespace", ns)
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
					if ns == "branches" {
						report.Branches++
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
			return nil
		}); err != nil {
			return err
		}
		n, err := buildBranchIndex(ctx, w)
		if err != nil {
			return err
		}
		report.Links = n
		return w.Put("meta", []byte("format"), []byte(storageFormat))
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
// destination (dst) in format 4 (the format-3 state tree plus the format-4
// branch index). It needs no protocol: block, index, root and
// result records are copied byte for byte; each block's full state snapshot
// becomes a state-tree root, and branch records drop their embedded state.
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
			if ns == "states" || ns == linksNS || ns == canonicalNS {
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

	// 3. Rewrite branch records without embedded state, derive the branch
	// index, then mark the current format.
	hasBranches := false
	for _, ns := range namespaces {
		hasBranches = hasBranches || ns == "branches"
	}
	return report, out.Update(ctx, func(w capstorage.Writer) error {
		if hasBranches {
			if err := in.View(ctx, func(r capstorage.Reader) error {
				return r.Scan("branches", nil, func(k, _ []byte) error {
					// gob matches fields by name: the legacy State field is skipped.
					var n branchNode
					if err := get(r, "branches", k, &n); err != nil {
						return err
					}
					tree, ok := trees[core.ID(k)]
					if !ok {
						return fmt.Errorf("branch %x has no state snapshot", k)
					}
					n.Prepared.Tree = tree
					report.Branches++
					return put(w, "branches", k, n)
				})
			}); err != nil {
				return err
			}
			n, err := buildBranchIndex(ctx, w)
			if err != nil {
				return err
			}
			report.Links = n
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
