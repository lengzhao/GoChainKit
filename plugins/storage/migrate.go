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

// MigrationReport summarizes a format 2 to 3 conversion.
type MigrationReport struct {
	Blocks, Branches, Nodes int
}

// MigrateFormat2 converts a format-2 ledger database (src) into an empty
// destination (dst) in format 3. It needs no protocol: block, index, root and
// result records are copied byte for byte; each block's full state snapshot
// becomes a state-tree root, and branch records drop their embedded state.
//
// Every converted state is checked before it is written: the tree must verify
// and hold exactly the snapshot's entries. Protocol commitments ("roots") are
// copied unchanged, so they stay valid by construction; run VerifyAll on the
// result (gochainkit-storage verify) for a protocol-level audit.
func MigrateFormat2(ctx context.Context, src, dst capstorage.Backend) (MigrationReport, error) {
	var report MigrationReport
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
	if err := out.View(ctx, func(tx capstorage.Reader) error {
		names, err := tx.Namespaces()
		if err == nil && len(names) != 0 {
			err = fmt.Errorf("destination database is not empty")
		}
		return err
	}); err != nil {
		return report, err
	}

	// 1. Copy every record except states and branches verbatim.
	if err := out.Update(ctx, func(w capstorage.Writer) error {
		for _, ns := range append(namespaces, "nodes", "stateRoots") {
			if ns == "states" {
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
				if ns == "states" || ns == "branches" {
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

	// 3. Rewrite branch records without embedded state, then mark format 3.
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
