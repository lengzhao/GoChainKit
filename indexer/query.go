package indexer

import (
	"context"
	"strings"

	db "github.com/lengzhao/GoChainKit/cap/storage"
)

func (x *Index) view(ctx context.Context, s Scope, at Point, fn func(db.Reader, string) error) error {
	if !s.valid() || !valid(at.ID) {
		return ErrInvalid
	}
	return x.db.View(ctx, func(r db.Reader) error {
		n := s.namespace()
		var current Point
		if e := get(r, n, "head", &current); e != nil {
			return e
		}
		if current != at {
			return ErrStale
		}
		return fn(r, n)
	})
}

func (x *Index) Block(ctx context.Context, s Scope, at Point, h uint64) (b Block, err error) {
	err = x.view(ctx, s, at, func(r db.Reader, n string) error { return get(r, n, blockKey(h), &b) })
	return
}

func (x *Index) ByHash(ctx context.Context, s Scope, at Point, id string) (b Block, err error) {
	err = x.view(ctx, s, at, func(r db.Reader, n string) error {
		var h uint64
		if e := get(r, n, "hash/"+id, &h); e != nil {
			return e
		}
		return get(r, n, blockKey(h), &b)
	})
	return
}

func (x *Index) Transaction(ctx context.Context, s Scope, at Point, id string) (t Transaction, err error) {
	err = x.view(ctx, s, at, func(r db.Reader, n string) error { return get(r, n, "tx/"+id, &t) })
	return
}

type Page struct {
	At   Point
	Rows []Transaction
	Next string
}

// List returns newest transactions first. A cursor binds to the previous
// row's block and position, so new blocks do not shift subsequent pages.
func (x *Index) List(ctx context.Context, s Scope, at Point, kind, value, cursor string, limit int) (Page, error) {
	switch kind {
	case "address", "message", "contract":
		if !valid(value) {
			return Page{}, ErrInvalid
		}
	case "event":
		if len(value) == 0 || len(value) > 512 {
			return Page{}, ErrInvalid
		}
	case "recent":
		if value != "" {
			return Page{}, ErrInvalid
		}
	default:
		return Page{}, ErrInvalid
	}
	if limit < 1 || limit > 100 {
		return Page{}, ErrInvalid
	}
	p := Page{At: at, Rows: []Transaction{}}
	err := x.view(ctx, s, at, func(r db.Reader, n string) error {
		pager, ok := r.(db.KeyPager)
		if !ok {
			return ErrInvalid
		}
		pre := prefix(kind, value)
		after := pre
		read := func(k string) (t Transaction, e error) {
			var id string
			if e = get(r, n, k, &id); e != nil {
				return
			}
			e = get(r, n, "tx/"+id, &t)
			return
		}
		if cursor != "" {
			if len(cursor) != 96 {
				return ErrInvalid
			}
			after += cursor[:32]
			last, e := read(after)
			if e != nil || last.Block != cursor[32:] {
				return ErrStale
			}
		}
		keys, e := pager.KeysAfter(n, []byte(after), limit+1)
		if e != nil {
			return e
		}
		for _, k := range keys {
			if !strings.HasPrefix(string(k), pre) {
				break
			}
			if len(p.Rows) == limit {
				last := p.Rows[limit-1]
				p.Next = position(last) + last.Block
				break
			}
			t, e := read(string(k))
			if e != nil {
				return e
			}
			p.Rows = append(p.Rows, t)
		}
		return nil
	})
	return p, err
}
