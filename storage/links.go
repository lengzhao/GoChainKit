package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

// Format 4 adds two derived namespaces to branch ledgers so imports, admission
// and start-up never walk or decode the full branch history:
//
//	branchLinks  block ID -> branchLink: parent, height, policy score and
//	             finality, and the block's confirmed-index entry counts
//	canonical    8-byte big-endian height -> canonical block ID
//
// Both are maintained in the same transaction as the block records and head
// they describe. Format 5 stores no separate branch record: the link holds the
// only branch-specific fields, and the rest of a block's branch record is
// assembled by ID from blocks, roots, stateRoots and results (loadBranch).
const (
	linksNS     = "branchLinks"
	canonicalNS = "canonical"
	linkVersion = 1
)

type branchLink struct {
	Parent    core.ID
	Height    uint64
	Score     []byte
	Finalized core.ID
	// Txs and Receipts count the block's confirmed-index entries, so start-up
	// can check the canonical index size without decoding it.
	Txs, Receipts uint64
}

func linkOf(n branchNode, height uint64) branchLink {
	return branchLink{Parent: n.Parent, Height: height, Score: bytes.Clone(n.Score), Finalized: n.Finalized, Txs: uint64(len(n.Prepared.Transactions)), Receipts: uint64(len(n.Prepared.Receipts))}
}

// sameFields reports whether a link agrees with the heavy record it indexes.
func (l branchLink) sameFields(n branchNode) bool {
	return l.Parent == n.Parent && bytes.Equal(l.Score, n.Score) && l.Finalized == n.Finalized && l.Txs == uint64(len(n.Prepared.Transactions)) && l.Receipts == uint64(len(n.Prepared.Receipts))
}

func encodeLink(l branchLink) []byte {
	out := []byte{linkVersion}
	out = binary.AppendUvarint(out, l.Height)
	for _, f := range [][]byte{[]byte(l.Parent), []byte(l.Finalized), l.Score} {
		out = binary.AppendUvarint(out, uint64(len(f)))
		out = append(out, f...)
	}
	out = binary.AppendUvarint(out, l.Txs)
	return binary.AppendUvarint(out, l.Receipts)
}

func decodeLink(data []byte) (branchLink, error) {
	var l branchLink
	bad := fmt.Errorf("invalid branch link record")
	if len(data) == 0 || data[0] != linkVersion {
		return l, bad
	}
	data = data[1:]
	num := func() (uint64, bool) {
		v, n := binary.Uvarint(data)
		if n <= 0 {
			return 0, false
		}
		data = data[n:]
		return v, true
	}
	field := func() ([]byte, bool) {
		n, ok := num()
		if !ok || n > uint64(len(data)) {
			return nil, false
		}
		v := bytes.Clone(data[:n])
		data = data[n:]
		return v, true
	}
	var ok bool
	if l.Height, ok = num(); !ok {
		return l, bad
	}
	parent, ok1 := field()
	final, ok2 := field()
	score, ok3 := field()
	if !ok1 || !ok2 || !ok3 {
		return l, bad
	}
	l.Parent, l.Finalized, l.Score = core.ID(parent), core.ID(final), score
	if l.Txs, ok = num(); !ok {
		return l, bad
	}
	if l.Receipts, ok = num(); !ok || len(data) != 0 {
		return l, bad
	}
	return l, nil
}

func heightKey(h uint64) []byte { return binary.BigEndian.AppendUint64(nil, h) }

func getLink(tx capstorage.Reader, id core.ID) (branchLink, error) {
	data, e := tx.Get(linksNS, []byte(id))
	if e == capstorage.ErrNotFound {
		return branchLink{}, core.ErrNotFound
	}
	if e != nil {
		return branchLink{}, e
	}
	return decodeLink(data)
}

func getCanonical(tx capstorage.Reader, h uint64) (core.ID, error) {
	data, e := tx.Get(canonicalNS, heightKey(h))
	if e == capstorage.ErrNotFound {
		return "", core.ErrNotFound
	}
	return core.ID(data), e
}

// branchView answers ancestry questions over branch records loaded on demand.
// A stored view reads branchLinks and uses the canonical height index to jump
// along the canonical chain, so every query costs O(side-branch length), not
// O(height). A map view (tests, migration) has no canonical index and walks
// parent links. Records are cached for the view's lifetime; branch records are
// immutable once published, so a view needs no lock across policy callbacks.
type branchView struct {
	links    map[core.ID]branchLink
	nodes    map[core.ID]branchNode
	loadLink func(core.ID) (branchLink, error)
	loadNode func(core.ID) (branchNode, error)
	// loadBlock reads stored block bytes without assembling a record.
	loadBlock func(core.ID) ([]byte, error)
	canonical func(uint64) (core.ID, error)
	// indexed returns the canonical block confirming tx, if any.
	indexed func(core.ID) (core.ID, bool, error)
	// floor is the persisted finality lower bound (Rewind): every canonical
	// head must descend from it, whatever its own record finalizes. When it
	// cannot be read, floorErr is set and every switch and rewind fails.
	floor    core.ID
	floorErr error
}

func (v *branchView) link(id core.ID) (branchLink, error) {
	if l, ok := v.links[id]; ok {
		return l, nil
	}
	if v.loadLink == nil {
		return branchLink{}, core.ErrNotFound
	}
	l, e := v.loadLink(id)
	if e != nil {
		return l, e
	}
	v.links[id] = l
	return l, nil
}

func (v *branchView) node(id core.ID) (branchNode, error) {
	if n, ok := v.nodes[id]; ok {
		return n, nil
	}
	if v.loadNode == nil {
		return branchNode{}, core.ErrNotFound
	}
	n, e := v.loadNode(id)
	if e != nil {
		return n, e
	}
	v.nodes[id] = n
	return n, nil
}

// block decodes the block id through the trusted path: a candidate was just
// fully validated by prepareCommit, and a stored block when it was imported.
func (v *branchView) block(ctx context.Context, p core.LedgerProtocol, id core.ID, access ...*bodyAccess) (core.Block, error) {
	var data []byte
	if n, ok := v.nodes[id]; ok {
		data = n.Prepared.Block
	} else if v.loadBlock != nil {
		var e error
		if data, e = v.loadBlock(id); e != nil {
			return nil, e
		}
	} else {
		n, e := v.node(id)
		if e != nil {
			return nil, e
		}
		data = n.Prepared.Block
	}
	return decodeLocalBlock(ctx, p, data, id, access...)
}

// add publishes a candidate in the view before it is stored.
func (v *branchView) add(id core.ID, n branchNode, l branchLink) {
	v.nodes[id], v.links[id] = n, l
}

// isCanonical reports whether id is the canonical block at its height.
func (v *branchView) isCanonical(id core.ID, l branchLink) (bool, error) {
	if v.canonical == nil {
		return false, nil
	}
	c, e := v.canonical(l.Height)
	if e == core.ErrNotFound {
		return false, nil
	}
	return c == id, e
}

// ancestorAt returns the ancestor of id at height h (id itself at its height).
func (v *branchView) ancestorAt(id core.ID, h uint64) (core.ID, error) {
	l, e := v.link(id)
	if e != nil {
		return "", e
	}
	if h > l.Height {
		return "", core.ErrNotFound
	}
	for l.Height > h {
		if ok, e := v.isCanonical(id, l); e != nil {
			return "", e
		} else if ok {
			return v.canonical(h)
		}
		parent := l.Parent
		pl, e := v.link(parent)
		if e != nil {
			return "", e
		}
		if pl.Height+1 != l.Height {
			return "", fmt.Errorf("branch height mismatch")
		}
		id, l = parent, pl
	}
	return id, nil
}

// isAncestor reports whether a is b or an ancestor of b. An unknown a is not.
func (v *branchView) isAncestor(a, b core.ID) (bool, error) {
	la, e := v.link(a)
	if e == core.ErrNotFound {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	lb, e := v.link(b)
	if e != nil {
		return false, e
	}
	if la.Height > lb.Height {
		return false, nil
	}
	x, e := v.ancestorAt(b, la.Height)
	return x == a, e
}

// forkPoint returns the common ancestor of a and b.
func (v *branchView) forkPoint(a, b core.ID) (core.ID, error) {
	la, e := v.link(a)
	if e != nil {
		return "", e
	}
	lb, e := v.link(b)
	if e != nil {
		return "", e
	}
	h := min(la.Height, lb.Height)
	if a, e = v.ancestorAt(a, h); e != nil {
		return "", e
	}
	if b, e = v.ancestorAt(b, h); e != nil {
		return "", e
	}
	for a != b {
		if h == 0 {
			return "", fmt.Errorf("disconnected genesis")
		}
		h--
		if a, e = v.ancestorAt(a, h); e != nil {
			return "", e
		}
		if b, e = v.ancestorAt(b, h); e != nil {
			return "", e
		}
	}
	return a, nil
}

// segment returns tip and its ancestors above stop, tip first. stop must be
// an ancestor of tip.
func (v *branchView) segment(tip, stop core.ID) ([]core.ID, error) {
	ls, e := v.link(stop)
	if e != nil {
		return nil, e
	}
	var out []core.ID
	for tip != stop {
		l, e := v.link(tip)
		if e != nil {
			return nil, e
		}
		if l.Height <= ls.Height {
			return nil, fmt.Errorf("branch segment does not reach its fork point")
		}
		out = append(out, tip)
		tip = l.Parent
	}
	return out, nil
}

// checkRepeated rejects a transaction already confirmed on parent's ancestry.
// Blocks above the fork point with head are inspected directly; the canonical
// part is answered by the confirmed-transaction index when the view has one.
func (v *branchView) checkRepeated(head, parent core.ID, txs map[core.ID]storedTransaction) error {
	if len(txs) == 0 {
		return nil
	}
	stop := core.ID("")
	if v.indexed != nil && head != "" {
		fork, e := v.forkPoint(head, parent)
		if e != nil {
			return e
		}
		stop = fork
		for tx := range txs {
			block, ok, e := v.indexed(tx)
			if e != nil {
				return e
			}
			if !ok {
				continue
			}
			if anc, e := v.isAncestor(block, fork); e != nil {
				return e
			} else if anc {
				return fmt.Errorf("transaction repeated in branch")
			}
		}
	}
	for cur := parent; cur != stop; {
		n, e := v.node(cur)
		if e != nil {
			return e
		}
		for tx := range txs {
			if _, exists := n.Prepared.Transactions[tx]; exists {
				return fmt.Errorf("transaction repeated in branch")
			}
		}
		cur = n.Parent
	}
	return nil
}

// mapView wraps a fully loaded graph. Heights are derived from parent links;
// a cycle or a dangling parent is reported by link.
func mapView(graph map[core.ID]branchNode) *branchView {
	v := &branchView{links: map[core.ID]branchLink{}, nodes: graph}
	visiting := map[core.ID]bool{}
	var load func(core.ID) (branchLink, error)
	load = func(id core.ID) (branchLink, error) {
		if l, ok := v.links[id]; ok {
			return l, nil
		}
		n, ok := graph[id]
		if !ok {
			return branchLink{}, core.ErrNotFound
		}
		if visiting[id] {
			return branchLink{}, fmt.Errorf("branch cycle")
		}
		visiting[id] = true
		defer delete(visiting, id)
		h := uint64(0)
		if n.Parent != "" {
			p, e := load(n.Parent)
			if e != nil {
				return branchLink{}, e
			}
			h = p.Height + 1
		}
		l := linkOf(n, h)
		v.links[id] = l
		return l, nil
	}
	v.loadLink = load
	return v
}

// storedView reads links, branch records, the canonical height index and the
// confirmed-transaction index, each in its own read transaction.
func (s *KVStore) storedView(ctx context.Context) *branchView {
	floor, floorErr := s.finalityFloor(ctx)
	return &branchView{
		floor:    floor,
		floorErr: floorErr,
		links:    map[core.ID]branchLink{},
		nodes:    map[core.ID]branchNode{},
		loadLink: func(id core.ID) (branchLink, error) { return s.loadLink(ctx, id) },
		loadNode: func(id core.ID) (branchNode, error) { return s.loadBranch(ctx, id) },
		loadBlock: func(id core.ID) (data []byte, e error) {
			e = s.view(ctx, func(tx capstorage.Reader) error { return get(tx, "blocks", []byte(id), &data) })
			return data, e
		},
		canonical: func(h uint64) (id core.ID, e error) {
			e = s.view(ctx, func(tx capstorage.Reader) error { id, e = getCanonical(tx, h); return e })
			return id, e
		},
		indexed: func(txID core.ID) (core.ID, bool, error) {
			var r storedTransaction
			e := s.view(ctx, func(tx capstorage.Reader) error { return get(tx, "transactions", []byte(txID), &r) })
			if e == core.ErrNotFound {
				return "", false, nil
			}
			return r.BlockID, e == nil, e
		},
	}
}

// putIndex writes the link of a new branch record and applies a canonical
// switch to the height index. Caller writes the branch record and head.
func putIndex(tx capstorage.Writer, id core.ID, l branchLink, plan branchPlan, switched bool) error {
	if e := tx.Put(linksNS, []byte(id), encodeLink(l)); e != nil {
		return e
	}
	if !switched {
		return nil
	}
	for _, h := range plan.Uncanonical {
		if e := tx.Delete(canonicalNS, heightKey(h)); e != nil {
			return e
		}
	}
	for _, c := range plan.Canonical {
		if e := tx.Put(canonicalNS, heightKey(c.Height), []byte(c.ID)); e != nil {
			return e
		}
	}
	return nil
}

// buildBranchIndex derives branchLinks and canonical in w from the branch
// records and head of a format-2 or format-3 database read through r (r and w
// may be the same transaction). It checks structure only (one genesis,
// parents present, no cycles); policy fields are copied and audited by Start
// and VerifyAll. Used by migration and format-3 snapshot restore.
func buildBranchIndex(ctx context.Context, r capstorage.Reader, w capstorage.Writer) (int, error) {
	if has, e := r.HasNamespace("branches"); e != nil || !has {
		return 0, e
	}
	// Keep only the light fields so memory is O(blocks), not O(history bytes).
	graph := map[core.ID]branchNode{}
	counts := map[core.ID][2]uint64{}
	if e := eachKey(ctx, r, "branches", func(k []byte) error {
		var n branchNode
		if e := get(r, "branches", k, &n); e != nil {
			return e
		}
		graph[core.ID(k)] = branchNode{Parent: n.Parent, Score: n.Score, Finalized: n.Finalized}
		counts[core.ID(k)] = [2]uint64{uint64(len(n.Prepared.Transactions)), uint64(len(n.Prepared.Receipts))}
		return nil
	}); e != nil {
		return 0, e
	}
	var head core.ID
	if e := get(r, "meta", []byte("head"), &head); e != nil {
		return 0, e
	}
	v := mapView(graph)
	for _, ns := range []string{linksNS, canonicalNS} {
		if has, e := w.HasNamespace(ns); e != nil {
			return 0, e
		} else if !has {
			if e := w.CreateNamespace(ns); e != nil {
				return 0, e
			}
		}
	}
	roots := 0
	for id := range graph {
		l, e := v.link(id)
		if e != nil {
			return 0, fmt.Errorf("branch %x: %w", []byte(id), e)
		}
		if l.Parent == "" {
			roots++
		}
		l.Txs, l.Receipts = counts[id][0], counts[id][1]
		if e := w.Put(linksNS, []byte(id), encodeLink(l)); e != nil {
			return 0, e
		}
	}
	if roots != 1 {
		return 0, fmt.Errorf("branch graph has %d roots", roots)
	}
	path, e := branchPath(graph, head)
	if e != nil {
		return 0, e
	}
	for _, id := range path {
		if e := w.Put(canonicalNS, heightKey(v.links[id].Height), []byte(id)); e != nil {
			return 0, e
		}
	}
	return len(graph), nil
}

// eachKey visits the keys of ns in order, paging keys when the backend offers
// cap/storage.KeyPager and falling back to Scan otherwise.
func eachKey(ctx context.Context, tx capstorage.Reader, ns string, fn func([]byte) error) error {
	if pager, ok := tx.(capstorage.KeyPager); ok {
		return forEachKey(ctx, pager, ns, fn)
	}
	return tx.Scan(ns, nil, func(k, _ []byte) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		return fn(k)
	})
}

// LedgerHeight implements chain.AncestorIndex from the link index.
func (s *KVStore) LedgerHeight(ctx context.Context, id core.ID) (uint64, error) {
	if s.policy == nil {
		return 0, chaincap.ErrNoHeightIndex
	}
	l, e := s.loadLink(ctx, id)
	return l.Height, e
}

// canonicalAt reports whether id is the canonical block at its height.
func (s *KVStore) canonicalAt(ctx context.Context, id core.ID) (bool, error) {
	var out bool
	e := s.view(ctx, func(tx capstorage.Reader) error {
		l, e := getLink(tx, id)
		if e != nil {
			return e
		}
		c, e := getCanonical(tx, l.Height)
		if e == core.ErrNotFound {
			return nil
		}
		out = c == id
		return e
	})
	return out, e
}

// AncestorAt implements chain.AncestorIndex. It walks links from anchor until
// it reaches a block that is canonical at its height and then reads the
// canonical height index, all in one read transaction, so a concurrent reorg
// cannot mix two chains: the answer is anchor's ancestor whatever the head.
func (s *KVStore) AncestorAt(ctx context.Context, anchor core.ID, h uint64) (core.ID, error) {
	if s.policy == nil {
		return "", chaincap.ErrNoHeightIndex
	}
	var out core.ID
	e := s.view(ctx, func(tx capstorage.Reader) error {
		v := &branchView{
			links:     map[core.ID]branchLink{},
			loadLink:  func(id core.ID) (branchLink, error) { return getLink(tx, id) },
			canonical: func(h uint64) (core.ID, error) { return getCanonical(tx, h) },
		}
		var e error
		out, e = v.ancestorAt(anchor, h)
		return e
	})
	return out, e
}

var _ chaincap.AncestorIndex = (*KVStore)(nil)
