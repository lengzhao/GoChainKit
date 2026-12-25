// Package startup coordinates business admission across concurrently
// recovering nodes. Internal recovery services start before admission.
package startup

import (
	"context"
	"sync"
)

type key struct{}
type Group struct {
	mu        sync.Mutex
	remaining int
	done      chan struct{}
	err       error
}

func WithGroup(ctx context.Context, count int) context.Context {
	return context.WithValue(ctx, key{}, &Group{remaining: count, done: make(chan struct{})})
}

func From(ctx context.Context) *Group {
	g, _ := ctx.Value(key{}).(*Group)
	return g
}

// Reserve adds restored children while their parent is still starting.
func (g *Group) Reserve(count int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.remaining > 0 {
		g.remaining += count
	}
}

func (g *Group) Fail(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil && g.remaining > 0 {
		g.remaining = 0
		g.err = err
		close(g.done)
	}
}

func (g *Group) Ready() bool {
	select {
	case <-g.done:
		return g.err == nil
	default:
		return false
	}
}

func (g *Group) Arrive(ctx context.Context) error {
	g.mu.Lock()
	if g.remaining > 0 {
		g.remaining--
		if g.remaining == 0 {
			g.err = ctx.Err()
			close(g.done)
		}
	}
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		g.Fail(ctx.Err())
		return ctx.Err()
	case <-g.done:
		return g.err
	}
}
