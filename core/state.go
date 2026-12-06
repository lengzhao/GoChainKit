package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ApplyStateChanges is the common state-transition rule used by models and
// storage. Nil/empty values are writes; deletions are explicit and disjoint.
// The returned state owns all bytes and the parent is never mutated.
func ApplyStateChanges(ctx context.Context, parent, writes map[string][]byte, deletes []string) (map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	removed := make(map[string]bool, len(deletes))
	for _, key := range deletes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if removed[key] {
			return nil, fmt.Errorf("duplicate state deletion")
		}
		if _, exists := writes[key]; exists {
			return nil, fmt.Errorf("state key both written and deleted")
		}
		removed[key] = true
	}
	next := make(map[string][]byte, len(parent)+len(writes))
	for key, value := range parent {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !removed[key] {
			next[key] = bytes.Clone(value)
		}
	}
	for key, value := range writes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next[key] = bytes.Clone(value)
	}
	return next, nil
}

// ReadState collects every entry of r into an owned map; nil reads as empty.
// It costs O(state) and exists for reference commitments, tests and tooling;
// execution paths should use Get or a narrow Scan instead.
func ReadState(ctx context.Context, r StateReader) (map[string][]byte, error) {
	out := map[string][]byte{}
	if r == nil {
		return out, ctx.Err()
	}
	err := r.Scan(ctx, nil, func(k, v []byte) error {
		out[string(k)] = v
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MapState is an immutable in-memory StateReader over an owned copy of state.
type MapState struct {
	state map[string][]byte
	keys  []string
	root  Commitment
}

// NewMapState copies state; later changes to the argument are not observed.
func NewMapState(state map[string][]byte, root Commitment) *MapState {
	s := &MapState{state: make(map[string][]byte, len(state)), keys: make([]string, 0, len(state)), root: root}
	for k, v := range state {
		s.state[k] = bytes.Clone(v)
		s.keys = append(s.keys, k)
	}
	sort.Strings(s.keys)
	return s
}
func (s *MapState) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v, ok := s.state[string(key)]
	if !ok {
		return nil, ErrNotFound
	}
	return bytes.Clone(v), nil
}
func (s *MapState) Scan(ctx context.Context, prefix []byte, fn func(key, value []byte) error) error {
	p := string(prefix)
	for i := sort.SearchStrings(s.keys, p); i < len(s.keys) && strings.HasPrefix(s.keys[i], p); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		k := s.keys[i]
		if err := fn([]byte(k), bytes.Clone(s.state[k])); err != nil {
			return err
		}
	}
	return ctx.Err()
}
func (s *MapState) Root() Commitment { return s.root }
func (s *MapState) Close() error     { return nil }

// Overlay is an uncommitted view of base with one validated change set applied.
// It reads base lazily, so its cost follows the keys actually touched. base must
// remain open and unchanged while the overlay is used; Close does not close it.
type Overlay struct {
	base    StateReader
	writes  map[string][]byte
	deletes map[string]bool
}

// NewOverlay validates and copies the change set; a nil base is empty state.
func NewOverlay(base StateReader, writes map[string][]byte, deletes []string) (*Overlay, error) {
	o := &Overlay{base: base, writes: make(map[string][]byte, len(writes)), deletes: make(map[string]bool, len(deletes))}
	for _, k := range deletes {
		if o.deletes[k] {
			return nil, fmt.Errorf("duplicate state deletion")
		}
		if _, ok := writes[k]; ok {
			return nil, fmt.Errorf("state key both written and deleted")
		}
		o.deletes[k] = true
	}
	for k, v := range writes {
		o.writes[k] = bytes.Clone(v)
	}
	return o, nil
}
func (o *Overlay) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k := string(key)
	if v, ok := o.writes[k]; ok {
		return bytes.Clone(v), nil
	}
	if o.deletes[k] || o.base == nil {
		return nil, ErrNotFound
	}
	return o.base.Get(ctx, key)
}

// Scan merges base and pending changes in ascending key order.
func (o *Overlay) Scan(ctx context.Context, prefix []byte, fn func(key, value []byte) error) error {
	p := string(prefix)
	var pending []string
	for k := range o.writes {
		if strings.HasPrefix(k, p) {
			pending = append(pending, k)
		}
	}
	sort.Strings(pending)
	emit := func(limit string, bounded bool) error {
		for len(pending) > 0 && (!bounded || pending[0] < limit) {
			k := pending[0]
			pending = pending[1:]
			if err := fn([]byte(k), bytes.Clone(o.writes[k])); err != nil {
				return err
			}
		}
		return nil
	}
	if o.base != nil {
		err := o.base.Scan(ctx, prefix, func(key, value []byte) error {
			k := string(key)
			if err := emit(k, true); err != nil {
				return err
			}
			if _, written := o.writes[k]; written {
				return nil // emitted below when reached, or already emitted
			}
			if o.deletes[k] {
				return nil
			}
			return fn(key, value)
		})
		if err != nil {
			return err
		}
	}
	if err := emit("", false); err != nil {
		return err
	}
	return ctx.Err()
}
func (o *Overlay) Root() Commitment { return "" }
func (o *Overlay) Close() error     { return nil }

// Changes returns owned copies of the overlay's change set, deletions sorted.
func (o *Overlay) Changes() (map[string][]byte, []string) {
	writes := make(map[string][]byte, len(o.writes))
	for k, v := range o.writes {
		writes[k] = bytes.Clone(v)
	}
	deletes := make([]string, 0, len(o.deletes))
	for k := range o.deletes {
		deletes = append(deletes, k)
	}
	sort.Strings(deletes)
	return writes, deletes
}

// MaterializeState returns the full state of base after the change set. It is
// the O(state) building block for reference commitments and full snapshots.
func MaterializeState(ctx context.Context, base StateReader, writes map[string][]byte, deletes []string) (map[string][]byte, error) {
	parent, err := ReadState(ctx, base)
	if err != nil {
		return nil, err
	}
	return ApplyStateChanges(ctx, parent, writes, deletes)
}

// NetChanges reduces a change set to its canonical difference against base:
// writes that keep an existing value and deletions of absent keys are dropped.
// It reads base only for the changed keys. Deletions are returned sorted, or
// nil when none remain.
func NetChanges(ctx context.Context, base StateReader, writes map[string][]byte, deletes []string) (map[string][]byte, []string, error) {
	out := make(map[string][]byte, len(writes))
	for k, v := range writes {
		var old []byte
		var err error = ErrNotFound
		if base != nil {
			old, err = base.Get(ctx, []byte(k))
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, nil, err
		}
		if err != nil || !bytes.Equal(old, v) {
			out[k] = bytes.Clone(v)
		}
	}
	var gone []string
	for _, k := range deletes {
		if base == nil {
			break
		}
		_, err := base.Get(ctx, []byte(k))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		gone = append(gone, k)
	}
	sort.Strings(gone)
	return out, gone, nil
}
