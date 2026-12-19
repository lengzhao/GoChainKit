package neighbor

import (
	"errors"
	"testing"
)

func TestReadOutboxBounds(t *testing.T) {
	f := newFixture(2)
	for _, tc := range []struct {
		name     string
		limits   OutboxLimits
		mutate   func(*Page)
		requests int
	}{
		{"page cap", OutboxLimits{MaxItems: 3, MaxPages: 1}, nil, 1},
		{"item cap", OutboxLimits{MaxItems: 2}, nil, 1},
		{"too many pages", OutboxLimits{MaxItems: 3}, func(p *Page) { p.Pages = 4 }, 1},
		{"empty first", OutboxLimits{MaxItems: 3}, func(p *Page) { p.Items = nil }, 1},
		{"other block", OutboxLimits{MaxItems: 3}, func(p *Page) {
			if p.Index == 1 {
				p.Block = "other"
			}
		}, 2},
		{"other hop", OutboxLimits{MaxItems: 3}, func(p *Page) { p.NextHop++ }, 1},
		{"wrong index", OutboxLimits{MaxItems: 3}, func(p *Page) { p.Index++ }, 1},
		{"incomplete", OutboxLimits{MaxItems: 3}, func(p *Page) { p.Pages = 1 }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := f.honest("node")
			n.mutate = tc.mutate
			items, err := ReadOutbox(t.Context(), n, nbr, f.a.canon[1], self, tc.limits)
			if !errors.Is(err, ErrProvider) || items != nil || n.requests != tc.requests {
				t.Fatalf("items=%d err=%v requests=%d", len(items), err, n.requests)
			}
		})
	}
	n := f.honest("node")
	if got, err := ReadOutbox(t.Context(), n, nbr, f.a.canon[2], self, OutboxLimits{}); err != nil || len(got) != 0 {
		t.Fatal("empty list", got, err)
	}
	n.pageErr = func(i uint32) error {
		if i == 1 {
			return ErrUnavailable
		}
		return nil
	}
	if got, err := ReadOutbox(t.Context(), n, nbr, f.a.canon[1], self, OutboxLimits{MaxItems: 3}); !errors.Is(err, ErrUnavailable) || got != nil {
		t.Fatal("partial response", got, err)
	}
}
