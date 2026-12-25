package node

import (
	"context"
	"sync"

	"github.com/lengzhao/GoChainKit/cap/startup"
)

type startupBarrier struct {
	mu        sync.Mutex
	remaining int
	done      chan struct{}
	err       error
}

func withBarrier(ctx context.Context, count int) context.Context {
	return startup.With(ctx, &startupBarrier{remaining: count, done: make(chan struct{})})
}

// Reserve adds restored children while their parent is still starting.
func (g *startupBarrier) Reserve(count int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.remaining > 0 {
		g.remaining += count
	}
}

func (g *startupBarrier) Fail(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil && g.remaining > 0 {
		g.remaining = 0
		g.err = err
		close(g.done)
	}
}

func (g *startupBarrier) Ready() bool {
	select {
	case <-g.done:
		return g.err == nil
	default:
		return false
	}
}

func (g *startupBarrier) Arrive(ctx context.Context) error {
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
