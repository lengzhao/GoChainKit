package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/core"
)

// pruneCandidates returns states strictly below both the finality and retention
// boundaries. Genesis and the head's parent remain available for recovery.
func pruneCandidates(ctx context.Context, graph map[core.ID]branchNode, head core.ID, retain uint64) ([]core.ID, error) {
	path, err := branchPath(graph, head)
	if err != nil {
		return nil, err
	}
	final := graph[head].Finalized
	if final == "" {
		return nil, nil
	}
	finalIndex := -1
	for i, id := range path {
		if id == final {
			finalIndex = i
			break
		}
	}
	if finalIndex < 0 {
		return nil, fmt.Errorf("finalized block is not an ancestor")
	}
	if retain < 1 {
		retain = 1
	}
	// Depth is counted in edges from genesis; only depths strictly below the
	// cutoff may be removed. Retain the finalized state itself.
	headDepth := uint64(len(path) - 1)
	if retain >= headDepth {
		return nil, nil
	}
	cutoff := headDepth - retain
	finalDepth := headDepth - uint64(finalIndex)
	if finalDepth < cutoff {
		cutoff = finalDepth
	}
	genesis := path[len(path)-1]
	depths := map[core.ID]uint64{genesis: 0}
	var result []core.ID
	for id := range graph {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := id
		var pending []core.ID
		visiting := map[core.ID]bool{}
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if _, ok := depths[cur]; ok {
				break
			}
			if visiting[cur] {
				return nil, fmt.Errorf("branch cycle")
			}
			n, ok := graph[cur]
			if !ok {
				return nil, core.ErrNotFound
			}
			if n.Parent == "" {
				return nil, fmt.Errorf("disconnected genesis")
			}
			visiting[cur] = true
			pending = append(pending, cur)
			cur = n.Parent
		}
		d := depths[cur]
		for i := len(pending) - 1; i >= 0; i-- {
			d++
			depths[pending[i]] = d
		}
		depth := depths[id]
		if depth > 0 && depth < cutoff {
			result = append(result, id)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result, nil
}

type pinnedReader struct {
	*statetree.Reader
	owner *KVStore
	tree  statetree.NodeID
	once  sync.Once
}

func (r *pinnedReader) Close() error {
	r.once.Do(func() {
		r.owner.pinsMu.Lock()
		defer r.owner.pinsMu.Unlock()
		r.owner.pins[r.tree]--
		if r.owner.pins[r.tree] == 0 {
			delete(r.owner.pins, r.tree)
		}
	})
	return nil
}

type markingStore struct {
	tx     capstorage.Reader
	marked map[statetree.NodeID]bool
}

func (m markingStore) Node(ctx context.Context, id statetree.NodeID) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := m.tx.Get("nodes", id[:])
	if errors.Is(err, capstorage.ErrNotFound) {
		return nil, statetree.ErrMissing
	}
	if err == nil {
		m.marked[id] = true
	}
	return data, err
}

// Prune removes old state versions and unreachable tree nodes. The caller must
// explicitly invoke it; retention is the number of canonical edges to keep.
func (s *KVStore) Prune(ctx context.Context, retain uint64) error {
	if s.group != nil {
		done, err := s.group.BeginWrite()
		if err != nil {
			return err
		}
		defer done()
	}
	protocolSafety, protocolOK := s.p.(chaincap.SideBranchPruning)
	policySafety, policyOK := s.policy.(chaincap.SideBranchPruning)
	removeSides := protocolOK && policyOK && protocolSafety.AllowsSideBranchPruning() && policySafety.AllowsSideBranchPruning()
	if err := lockWithContext(ctx, s.pruneMu.TryLock); err != nil {
		return err
	}
	defer s.pruneMu.Unlock()
	if err := lockWithContext(ctx, s.pinsMu.TryLock); err != nil {
		return err
	}
	defer s.pinsMu.Unlock()
	if err := lockWithContext(ctx, s.mu.TryRLock); err != nil {
		return err
	}
	defer s.mu.RUnlock()
	if s.db == nil {
		return core.ErrClosed
	}
	if s.policy == nil {
		return fmt.Errorf("pruning requires branch finality")
	}
	err := s.db.Update(ctx, func(tx capstorage.Writer) error {
		var head core.ID
		if err := get(tx, "meta", []byte("head"), &head); err != nil {
			return err
		}
		pager, ok := tx.(capstorage.KeyPager)
		if !ok {
			return fmt.Errorf("backend does not support key pagination")
		}
		// The light link index carries parents and finality.
		graph := map[core.ID]branchNode{}
		if err := tx.Scan(linksNS, nil, func(k, v []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			l, err := decodeLink(v)
			if err != nil {
				return err
			}
			graph[core.ID(k)] = branchNode{Parent: l.Parent, Finalized: l.Finalized}
			return nil
		}); err != nil {
			return err
		}
		if s.finality != nil {
			if err := protectFinality(tx, graph, head); err != nil {
				return err
			}
		}
		candidates, err := pruneCandidates(ctx, graph, head, retain)
		if err != nil {
			return err
		}
		if s.finality != nil {
			// Historical committee authorization reads the state following
			// each installed checkpoint when replaying the proof chain.
			anchors := map[core.ID]bool{}
			if err := tx.Scan(decisionNS, nil, func(_, raw []byte) error {
				var p publication
				if err := decodeGob(raw, &p); err != nil {
					return err
				}
				anchors[p.Decision.From.ID] = true
				return ctx.Err()
			}); err != nil {
				return err
			}
			if policy, ok := s.finality.(interface{ RetainValidationStates() bool }); ok && policy.RetainValidationStates() {
				// Registrations may select any canonical predecessor, including
				// heights between checkpoints not yet known to this node.
				for id := head; id != ""; id = graph[id].Parent {
					anchors[id] = true
				}
			}
			candidates = slices.DeleteFunc(candidates, func(id core.ID) bool { return anchors[id] })
		}
		// Without candidates no state is pruned, but the node sweep below still
		// reclaims nodes only evicted side blocks referenced.
		has, err := tx.HasNamespace("prunedStates")
		if err != nil {
			return err
		}
		if !has && len(candidates) > 0 {
			if err = tx.CreateNamespace("prunedStates"); err != nil {
				return err
			}
		}
		for _, id := range candidates {
			var root statetree.NodeID
			rootErr := get(tx, "stateRoots", []byte(id), &root)
			if rootErr == core.ErrNotFound {
				marker, markerErr := tx.Get("prunedStates", []byte(id))
				if markerErr != nil && markerErr != capstorage.ErrNotFound {
					return markerErr
				}
				if markerErr == capstorage.ErrNotFound || !bytes.Equal(marker, []byte{1}) {
					return fmt.Errorf("missing state root for %x", []byte(id))
				}
				continue
			}
			if rootErr != nil {
				return rootErr
			}
			if err = tx.Put("prunedStates", []byte(id), []byte{1}); err != nil {
				return err
			}
			if err = tx.Delete("stateRoots", []byte(id)); err != nil {
				return err
			}
		}
		if removeSides {
			removable, err := removableSideBranches(ctx, graph, head, candidates)
			if err != nil {
				return err
			}
			if len(removable) > 0 {
				s.sidesDirty.Store(true)
			}
			for id := range removable {
				for _, bucket := range []string{"prunedStates", linksNS, "blocks", "stateRoots", "roots", "results"} {
					if err := tx.Delete(bucket, []byte(id)); err != nil {
						return err
					}
				}
			}
		}
		marked := map[statetree.NodeID]bool{}
		store := markingStore{tx: tx, marked: marked}
		if err = forEachKey(ctx, pager, "stateRoots", func(k []byte) error {
			var root statetree.NodeID
			if e := get(tx, "stateRoots", k, &root); e != nil {
				return e
			}
			_, _, e := statetree.Verify(ctx, store, root)
			return e
		}); err != nil {
			return err
		}
		for root := range s.pins {
			if _, _, err = statetree.Verify(ctx, store, root); err != nil {
				return err
			}
		}
		if err = forEachKey(ctx, pager, "nodes", func(k []byte) error {
			if len(k) != len(statetree.NodeID{}) {
				return fmt.Errorf("invalid node key")
			}
			var id statetree.NodeID
			copy(id[:], k)
			if !marked[id] {
				return tx.Delete("nodes", k)
			}
			return nil
		}); err != nil {
			return err
		}
		return ctx.Err()
	})
	if errors.Is(err, capstorage.ErrCommitUnknown) {
		return errors.Join(core.ErrCommitUnknown, err)
	}
	return err
}

func removableSideBranches(ctx context.Context, graph map[core.ID]branchNode, head core.ID, candidates []core.ID) (map[core.ID]bool, error) {
	candidate := make(map[core.ID]bool, len(candidates))
	for _, id := range candidates {
		candidate[id] = true
	}
	keep := map[core.ID]bool{}
	for id := range graph {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if candidate[id] {
			continue
		}
		for id != "" && !keep[id] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			n, ok := graph[id]
			if !ok {
				return nil, core.ErrNotFound
			}
			keep[id] = true
			id = n.Parent
		}
	}
	canonical, err := branchPath(graph, head)
	if err != nil {
		return nil, err
	}
	for _, id := range canonical {
		keep[id] = true
	}
	result := map[core.ID]bool{}
	for id := range candidate {
		if !keep[id] {
			result[id] = true
		}
	}
	return result, nil
}

func lockWithContext(ctx context.Context, try func() bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if try() {
			return nil
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func forEachKey(ctx context.Context, pager capstorage.KeyPager, bucket string, fn func([]byte) error) error {
	var after []byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		keys, err := pager.KeysAfter(bucket, after, 1024)
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			return nil
		}
		for _, key := range keys {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fn(key); err != nil {
				return err
			}
		}
		after = keys[len(keys)-1]
	}
}

// Local housekeeping runs after recovery and never participates in execution.
// Use a fresh delay after each sweep to avoid back-to-back long transactions.
func (s *KVStore) startPruning() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pruneInterval == 0 || s.stopped || s.pruneCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.pruneCancel, s.pruneDone = cancel, done
	go func() {
		defer close(done)
		timer := time.NewTimer(s.pruneInterval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if err := s.Prune(ctx, s.pruneRetain); err != nil && ctx.Err() == nil {
					slog.Error("automatic state prune failed", "error", err)
				}
				timer.Reset(s.pruneInterval)
			}
		}
	}()
}
