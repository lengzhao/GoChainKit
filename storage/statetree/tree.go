package statetree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
)

// Store supplies encoded nodes by ID. It returns ErrMissing (or an error
// wrapping it) for an absent node. Implementations may cache freely: nodes are
// immutable. Store errors other than ErrMissing are returned unchanged.
type Store interface {
	Node(ctx context.Context, id NodeID) ([]byte, error)
}

// MapStore is an in-memory Store, mainly for tests and tooling.
type MapStore map[NodeID][]byte

func (m MapStore) Node(ctx context.Context, id NodeID) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	enc, ok := m[id]
	if !ok {
		return nil, ErrMissing
	}
	return enc, nil
}

// Put adds nodes returned by Apply.
func (m MapStore) Put(nodes map[NodeID][]byte) {
	for id, enc := range nodes {
		m[id] = enc
	}
}

func load(ctx context.Context, s Store, r ref) (node, error) {
	if r.mem != nil {
		return r.mem, nil
	}
	if r.id == EmptyRoot {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	enc, err := s.Node(ctx, r.id)
	if err != nil {
		return nil, err
	}
	if hashNode(enc) != r.id {
		return nil, fmt.Errorf("%w: hash mismatch", ErrCorrupt)
	}
	return decode(enc)
}

// Apply returns the root of base with writes and deletes applied, plus every
// node created on the way (encoded, keyed by ID) for the caller to persist.
// Deletions follow core.ApplyStateChanges: unique, disjoint from writes;
// deleting an absent key is a no-op. A present empty value differs from an
// absent key. Unchanged inputs yield the same root and no new nodes.
func Apply(ctx context.Context, s Store, base NodeID, writes map[string][]byte, deletes []string) (NodeID, map[NodeID][]byte, error) {
	seen := make(map[string]bool, len(deletes))
	for _, k := range deletes {
		if seen[k] {
			return base, nil, fmt.Errorf("statetree: duplicate deletion")
		}
		if _, ok := writes[k]; ok {
			return base, nil, fmt.Errorf("statetree: key both written and deleted")
		}
		seen[k] = true
	}
	keys := make([]string, 0, len(writes))
	for k := range writes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	dels := append([]string(nil), deletes...)
	sort.Strings(dels)
	root := ref{id: base}
	var err error
	for _, k := range dels {
		if root, _, err = remove(ctx, s, root, toNibbles([]byte(k))); err != nil {
			return base, nil, err
		}
	}
	for _, k := range keys {
		value := writes[k]
		if value == nil {
			value = []byte{}
		}
		if root, err = insert(ctx, s, root, toNibbles([]byte(k)), bytes.Clone(value)); err != nil {
			return base, nil, err
		}
	}
	out := map[NodeID][]byte{}
	id := commit(root, out)
	return id, out, nil
}

func commit(r ref, out map[NodeID][]byte) NodeID {
	if r.mem == nil {
		return r.id
	}
	enc := encode(r.mem, func(c ref) NodeID { return commit(c, out) })
	id := hashNode(enc)
	out[id] = enc
	return id
}

func mem(n node) ref { return ref{mem: n} }

// place stores value at the remaining nibble path below a new branch.
func place(b *branch, rest, value []byte) {
	if len(rest) == 0 {
		b.value, b.hasValue = value, true
		return
	}
	b.children[rest[0]] = mem(&leaf{path: rest[1:], value: value})
}
func wrap(prefix []byte, child ref) ref {
	if len(prefix) == 0 {
		return child
	}
	return mem(&ext{path: prefix, child: child})
}

func insert(ctx context.Context, s Store, r ref, k, v []byte) (ref, error) {
	n, err := load(ctx, s, r)
	if err != nil {
		return r, err
	}
	switch n := n.(type) {
	case nil:
		return mem(&leaf{path: k, value: v}), nil
	case *leaf:
		if bytes.Equal(n.path, k) {
			if bytes.Equal(n.value, v) {
				return r, nil
			}
			return mem(&leaf{path: k, value: v}), nil
		}
		cp := commonPrefix(n.path, k)
		b := &branch{}
		place(b, n.path[cp:], n.value)
		place(b, k[cp:], v)
		return wrap(k[:cp], mem(b)), nil
	case *ext:
		cp := commonPrefix(n.path, k)
		if cp == len(n.path) {
			child, err := insert(ctx, s, n.child, k[cp:], v)
			if err != nil || same(child, n.child) {
				return r, err
			}
			return mem(&ext{path: n.path, child: child}), nil
		}
		b := &branch{}
		rest := n.path[cp:]
		if len(rest) == 1 {
			b.children[rest[0]] = n.child
		} else {
			b.children[rest[0]] = mem(&ext{path: rest[1:], child: n.child})
		}
		place(b, k[cp:], v)
		return wrap(k[:cp], mem(b)), nil
	case *branch:
		nb := *n
		if len(k) == 0 {
			if n.hasValue && bytes.Equal(n.value, v) {
				return r, nil
			}
			nb.value, nb.hasValue = v, true
			return mem(&nb), nil
		}
		child, err := insert(ctx, s, n.children[k[0]], k[1:], v)
		if err != nil || same(child, n.children[k[0]]) {
			return r, err
		}
		nb.children[k[0]] = child
		return mem(&nb), nil
	}
	return r, ErrCorrupt
}

func remove(ctx context.Context, s Store, r ref, k []byte) (ref, bool, error) {
	n, err := load(ctx, s, r)
	if err != nil {
		return r, false, err
	}
	switch n := n.(type) {
	case nil:
		return r, false, nil
	case *leaf:
		if bytes.Equal(n.path, k) {
			return ref{}, true, nil
		}
		return r, false, nil
	case *ext:
		if !bytes.HasPrefix(k, n.path) {
			return r, false, nil
		}
		child, found, err := remove(ctx, s, n.child, k[len(n.path):])
		if err != nil || !found {
			return r, false, err
		}
		out, err := joinPath(ctx, s, n.path, child)
		return out, true, err
	case *branch:
		nb := *n
		if len(k) == 0 {
			if !n.hasValue {
				return r, false, nil
			}
			nb.value, nb.hasValue = nil, false
		} else {
			child, found, err := remove(ctx, s, n.children[k[0]], k[1:])
			if err != nil || !found {
				return r, false, err
			}
			nb.children[k[0]] = child
		}
		out, err := collapse(ctx, s, &nb)
		return out, true, err
	}
	return r, false, ErrCorrupt
}

// joinPath places child below prefix in canonical form, merging paths.
func joinPath(ctx context.Context, s Store, prefix []byte, child ref) (ref, error) {
	n, err := load(ctx, s, child)
	if err != nil {
		return child, err
	}
	switch n := n.(type) {
	case nil:
		return ref{}, nil
	case *leaf:
		return mem(&leaf{path: concat(prefix, n.path), value: n.value}), nil
	case *ext:
		return mem(&ext{path: concat(prefix, n.path), child: n.child}), nil
	case *branch:
		return wrap(prefix, child), nil
	}
	return child, ErrCorrupt
}

// collapse restores the branch invariant after a removal.
func collapse(ctx context.Context, s Store, b *branch) (ref, error) {
	switch entries := b.entries(); {
	case entries == 0:
		return ref{}, nil
	case entries == 1 && b.hasValue:
		return mem(&leaf{path: []byte{}, value: b.value}), nil
	case entries == 1:
		for i, c := range b.children {
			if !c.empty() {
				return joinPath(ctx, s, []byte{byte(i)}, c)
			}
		}
	}
	return mem(b), nil
}

// Get returns an owned copy of the value and whether key is present.
func Get(ctx context.Context, s Store, root NodeID, key []byte) ([]byte, bool, error) {
	k := toNibbles(key)
	r := ref{id: root}
	for {
		n, err := load(ctx, s, r)
		if err != nil {
			return nil, false, err
		}
		switch n := n.(type) {
		case nil:
			return nil, false, nil
		case *leaf:
			if bytes.Equal(n.path, k) {
				return bytes.Clone(n.value), true, nil
			}
			return nil, false, nil
		case *ext:
			if !bytes.HasPrefix(k, n.path) {
				return nil, false, nil
			}
			k, r = k[len(n.path):], n.child
			if err := expectBranch(ctx, s, r); err != nil {
				return nil, false, err
			}
		case *branch:
			if len(k) == 0 {
				if n.hasValue {
					return bytes.Clone(n.value), true, nil
				}
				return nil, false, nil
			}
			if n.children[k[0]].empty() {
				return nil, false, nil
			}
			k, r = k[1:], n.children[k[0]]
		}
	}
}

// expectBranch enforces that an extension never points at a non-branch; the
// child is loaded anyway by the caller's next step, so this costs a decode.
func expectBranch(ctx context.Context, s Store, r ref) error {
	n, err := load(ctx, s, r)
	if err != nil {
		return err
	}
	if _, ok := n.(*branch); !ok {
		return fmt.Errorf("%w: extension child is not a branch", ErrCorrupt)
	}
	return nil
}

type scanner struct {
	ctx context.Context
	s   Store
	fn  func(key, value []byte) error
}

// Scan visits keys starting with prefix in ascending byte order. Keys and
// values passed to fn are owned copies; an error from fn stops the scan and is
// returned unchanged.
func Scan(ctx context.Context, s Store, root NodeID, prefix []byte, fn func(key, value []byte) error) error {
	sc := scanner{ctx, s, fn}
	return sc.seek(ref{id: root}, nil, toNibbles(prefix), false)
}

// seek descends towards the prefix p, then emits the subtree in order.
func (sc scanner) seek(r ref, acc, p []byte, underExt bool) error {
	n, err := load(sc.ctx, sc.s, r)
	if err != nil {
		return err
	}
	if underExt {
		if _, ok := n.(*branch); !ok {
			return fmt.Errorf("%w: extension child is not a branch", ErrCorrupt)
		}
	}
	switch n := n.(type) {
	case nil:
		return nil
	case *leaf:
		if bytes.HasPrefix(n.path, p) {
			return sc.emit(concat(acc, n.path), n.value)
		}
		return nil
	case *ext:
		switch {
		case bytes.HasPrefix(n.path, p):
			return sc.seek(n.child, concat(acc, n.path), nil, true)
		case bytes.HasPrefix(p, n.path):
			return sc.seek(n.child, concat(acc, n.path), p[len(n.path):], true)
		}
		return nil
	case *branch:
		if len(p) > 0 {
			c := n.children[p[0]]
			if c.empty() {
				return nil
			}
			return sc.seek(c, concat(acc, []byte{p[0]}), p[1:], false)
		}
		if n.hasValue {
			if err := sc.emit(acc, n.value); err != nil {
				return err
			}
		}
		for i, c := range n.children {
			if !c.empty() {
				if err := sc.seek(c, concat(acc, []byte{byte(i)}), nil, false); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func (sc scanner) emit(nibbles, value []byte) error {
	key, err := fromNibbles(nibbles)
	if err != nil {
		return err
	}
	if err := sc.ctx.Err(); err != nil {
		return err
	}
	return sc.fn(key, bytes.Clone(value))
}

// Verify loads every node reachable from root, checking hashes, canonical
// encoding and structure, and returns the number of nodes and entries.
func Verify(ctx context.Context, s Store, root NodeID) (nodes, entries int, err error) {
	var walk func(r ref, underExt bool, depth int) error
	walk = func(r ref, underExt bool, depth int) error {
		n, err := load(ctx, s, r)
		if err != nil {
			return err
		}
		if n == nil {
			return nil
		}
		nodes++
		if underExt {
			if _, ok := n.(*branch); !ok {
				return fmt.Errorf("%w: extension child is not a branch", ErrCorrupt)
			}
		}
		switch n := n.(type) {
		case *leaf:
			if (depth+len(n.path))%2 != 0 {
				return fmt.Errorf("%w: odd key path", ErrCorrupt)
			}
			entries++
		case *ext:
			return walk(n.child, true, depth+len(n.path))
		case *branch:
			if n.hasValue {
				if depth%2 != 0 {
					return fmt.Errorf("%w: odd key path", ErrCorrupt)
				}
				entries++
			}
			for _, c := range n.children {
				if !c.empty() {
					if err := walk(c, false, depth+1); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	err = walk(ref{id: root}, false, 0)
	return nodes, entries, err
}

// IsMissing reports whether err denotes an absent node.
func IsMissing(err error) bool { return errors.Is(err, ErrMissing) }
