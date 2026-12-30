// Package indexer maintains a rebuildable canonical history separate from consensus storage.
package indexer

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	db "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/pluginkit"
)

type Transaction struct {
	Kind, Signature, ID, From, To, Amount, Fee, Status string
	Height                                             uint64
	Block                                              string
	Index                                              uint64
	Contract                                           string
	Events                                             []string
	Messages                                           []string
}

// FeePoint stores the applied and next gas price with the canonical block.
type FeePoint struct {
	Applied, Next    string
	GasUsed, LoadBPS uint64
}
type Block struct {
	Pricing                     *FeePoint `json:",omitempty"`
	ID, Parent, Producer, Chain string
	Height                      uint64
	Txs                         []Transaction
}
type Point struct {
	Height uint64
	ID     string
}

// Source resolves every height against the same immutable head.
type Source interface {
	At(context.Context, uint64) (Block, error)
}
type Config struct {
	Batch int `json:"batch"`
}
type Deps struct {
	Backend db.Backend `json:"backend"`
}
type Index struct {
	backend db.Backend
	db      db.Database
	batch   int
}

func init() { pluginkit.Register("indexer/history", New) }
func New(c Config, d Deps) (*Index, error) {
	if c.Batch == 0 {
		c.Batch = 32
	}
	if d.Backend == nil || c.Batch < 1 || c.Batch > 256 {
		return nil, fmt.Errorf("indexer: backend and batch in [1,256] required")
	}
	return &Index{backend: d.Backend, batch: c.Batch}, nil
}
func (x *Index) Start(ctx context.Context) error {
	if x.db != nil {
		return errors.New("index already open")
	}
	store, e := x.backend.Open(ctx)
	if e != nil {
		return e
	}
	if err := store.View(ctx, func(r db.Reader) error {
		if _, ok := r.(db.KeyPager); !ok {
			return errors.New("index backend requires bounded key pagination")
		}
		return nil
	}); err != nil {
		return errors.Join(err, store.Close())
	}
	x.db = store
	return nil
}
func (x *Index) Stop(context.Context) error {
	if x.db == nil {
		return nil
	}
	err := x.db.Close()
	x.db = nil
	return err
}

type Scope struct {
	Shard uint64
	Chain string
}

func (s Scope) namespace() string { return fmt.Sprintf("history-v1/%d/%s", s.Shard, s.Chain) }
func valid(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func (s Scope) valid() bool { return s.Shard > 0 && valid(s.Chain) }

var ErrStale = errors.New("index snapshot changed")
var ErrInvalid = errors.New("invalid index query")

func get(r db.Reader, n, k string, v any) error {
	data, e := r.Get(n, []byte(k))
	if e != nil {
		return e
	}
	return json.Unmarshal(data, v)
}
func put(w db.Writer, n, k string, v any) error {
	data, e := json.Marshal(v)
	if e != nil {
		return e
	}
	return w.Put(n, []byte(k), data)
}
func blockKey(h uint64) string { return fmt.Sprintf("b/%016x", h) }
func (x *Index) Head(ctx context.Context, s Scope) (p Point, err error) {
	if !s.valid() {
		return p, ErrInvalid
	}
	err = x.db.View(ctx, func(r db.Reader) error { return get(r, s.namespace(), "head", &p) })
	return
}

// Advance stages a bounded batch outside the write transaction. A fork is
// truncated and replaced together with all affected secondary keys. A live
// reader never sees mixed branches. An interrupted backfill resumes at Head.
func (x *Index) Advance(ctx context.Context, s Scope, head Point, src Source) (Point, error) {
	if !s.valid() || !valid(head.ID) || src == nil {
		return Point{}, ErrInvalid
	}
	old, err := x.Head(ctx, s)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return Point{}, err
	}
	if old == head {
		return old, nil
	}
	n := s.namespace()
	load := func(h uint64) (Block, error) {
		b, e := src.At(ctx, h)
		if e != nil {
			return Block{}, e
		}
		if b.Height != h || b.Chain != s.Chain || !valid(b.ID) || h == head.Height && b.ID != head.ID {
			return Block{}, ErrStale
		}
		return b, nil
	}
	var base Point
	if old.ID != "" {
		// Try the usual append case before searching for the last common ancestor.
		hi := min(old.Height, head.Height)
		var lo uint64
		mid := hi
		for {
			b, e := load(mid)
			if e != nil {
				return old, e
			}
			var local Block
			if e = x.db.View(ctx, func(r db.Reader) error { return get(r, n, blockKey(mid), &local) }); e != nil {
				return old, e
			}
			if b.ID == local.ID {
				base = Point{mid, b.ID}
				if mid == hi {
					break
				}
				lo = mid + 1
			} else {
				if mid == 0 {
					return old, errors.New("genesis mismatch")
				}
				hi = mid - 1
			}
			if lo > hi {
				break
			}
			mid = lo + (hi-lo)/2
		}
	}
	next := base
	var batch []Block
	for len(batch) < x.batch && next != head {
		h := uint64(0)
		if next.ID != "" {
			h = next.Height + 1
		}
		b, e := load(h)
		if e != nil {
			return old, e
		}
		if h > 0 && b.Parent != next.ID {
			return old, ErrStale
		}
		b.Txs = slices.Clone(b.Txs)
		for i := range b.Txs {
			t := &b.Txs[i]
			if !valid(t.ID) {
				return old, ErrInvalid
			}
			t.Height, t.Index, t.Block = h, uint64(i), b.ID
		}
		batch = append(batch, b)
		next = Point{h, b.ID}
	}
	err = x.db.Update(ctx, func(w db.Writer) error {
		var current Point
		e := get(w, n, "head", &current)
		if errors.Is(e, db.ErrNotFound) && old.ID == "" {
			if e = w.CreateNamespace(n); e != nil {
				return e
			}
		} else if e != nil {
			return e
		}
		if current != old {
			return ErrStale
		}
		for h := old.Height; h > base.Height; h-- {
			var b Block
			if e = get(w, n, blockKey(h), &b); e != nil {
				return e
			}
			if e = apply(w, n, b, false); e != nil {
				return e
			}
		}
		for _, b := range batch {
			if e = apply(w, n, b, true); e != nil {
				return e
			}
		}
		return put(w, n, "head", next)
	})
	if err != nil {
		return old, err
	}
	return next, nil
}

func position(t Transaction) string    { return fmt.Sprintf("%016x%016x", ^t.Height, ^t.Index) }
func prefix(kind, value string) string { return kind + "/" + hex.EncodeToString([]byte(value)) + "/" }
func apply(w db.Writer, n string, b Block, add bool) error {
	set := func(key string, value any) error {
		if !add {
			return w.Delete(n, []byte(key))
		}
		return put(w, n, key, value)
	}
	if e := set(blockKey(b.Height), b); e != nil {
		return e
	}
	if e := set("hash/"+b.ID, b.Height); e != nil {
		return e
	}
	for _, t := range b.Txs {
		key := "tx/" + t.ID
		if add {
			if _, e := w.Get(n, []byte(key)); e == nil {
				return errors.New("duplicate canonical transaction")
			} else if !errors.Is(e, db.ErrNotFound) {
				return e
			}
		}
		if e := set(key, t); e != nil {
			return e
		}
		keys := map[string]bool{prefix("recent", ""): true}
		for _, addr := range []string{t.From, t.To} {
			if addr != "" {
				keys[prefix("address", addr)] = true
			}
		}
		if t.Contract != "" {
			keys[prefix("contract", t.Contract)] = true
		}
		for _, kind := range t.Events {
			keys[prefix("event", kind)] = true
		}
		for _, id := range t.Messages {
			keys[prefix("message", id)] = true
		}
		for k := range keys {
			if e := set(k+position(t), t.ID); e != nil {
				return e
			}
		}
	}
	return nil
}
