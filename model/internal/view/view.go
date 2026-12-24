// Package view provides a mutable read-through state view for model execution.
// Reads hit local changes first and fall back to the parent snapshot by key, so
// execution cost follows the keys a block touches rather than the state size.
package view

import (
	"bytes"
	"context"
	"sort"

	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
)

// View is confined to one execution and is not safe for concurrent use. The
// parent must stay open and unchanged for the view's lifetime.
type View struct {
	base    core.StateReader
	writes  map[string][]byte
	deleted map[string]bool
}

func New(base core.StateReader) *View {
	return &View{base: base, writes: map[string][]byte{}, deleted: map[string]bool{}}
}

// Get returns an owned copy and whether the key is present.
func (v *View) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if value, ok := v.writes[key]; ok {
		return bytes.Clone(value), true, nil
	}
	if v.deleted[key] {
		return nil, false, ctx.Err()
	}
	return Read(ctx, v.base, key)
}

// Read adapts a snapshot for both plain views and journal baselines.
// A missing key joined with a storage fault must abort execution.
func Read(ctx context.Context, base core.StateReader, key string) ([]byte, bool, error) {
	if base == nil {
		return nil, false, ctx.Err()
	}
	value, err := base.Get(ctx, []byte(key))
	if replication.OnlyMissing(err) {
		return nil, false, ctx.Err()
	}
	if err != nil {
		return nil, false, err
	}
	return value, true, nil
}
func (v *View) Has(ctx context.Context, key string) (bool, error) {
	_, ok, err := v.Get(ctx, key)
	return ok, err
}
func (v *View) Set(key string, value []byte) {
	delete(v.deleted, key)
	v.writes[key] = bytes.Clone(value)
}
func (v *View) Delete(key string) {
	delete(v.writes, key)
	v.deleted[key] = true
}

// Scan visits the merged view under prefix in ascending key order.
func (v *View) Scan(ctx context.Context, prefix string, fn func(key string, value []byte) error) error {
	deletes := make([]string, 0, len(v.deleted))
	for k := range v.deleted {
		deletes = append(deletes, k)
	}
	o, err := core.NewOverlay(v.base, v.writes, deletes)
	if err != nil {
		return err
	}
	return o.Scan(ctx, []byte(prefix), func(k, value []byte) error { return fn(string(k), value) })
}

// Changes returns owned writes and sorted deletions relative to the parent.
// Deletions of keys only written locally are included; core.ApplyStateChanges
// and Overlay treat deleting an absent key as a no-op.
func (v *View) Changes() (map[string][]byte, []string) {
	writes := make(map[string][]byte, len(v.writes))
	for k, value := range v.writes {
		writes[k] = bytes.Clone(value)
	}
	deletes := make([]string, 0, len(v.deleted))
	for k := range v.deleted {
		deletes = append(deletes, k)
	}
	sort.Strings(deletes)
	return writes, deletes
}
