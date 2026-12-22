package shard

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSupervisorRetryAndStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempts := 0
	started := make(chan struct{})
	s := newSupervisor(Expand{P2P: "/ip4/127.0.0.1/tcp/8000", API: "127.0.0.1:9000"}, func(ctx context.Context, id uint64, ep Endpoint, running func()) error {
		attempts++
		if attempts == 1 {
			return errors.New("open failed")
		}
		running()
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	s.ensure(ctx, 6, 0)
	<-s.running[6].stopped
	first := s.running[6]
	if first.err == nil || first.api != "" {
		t.Fatal("failed child advertised")
	}
	s.ensure(ctx, 6, 0)
	if s.running[6] != first {
		t.Fatal("backoff ignored")
	}
	first.retry = time.Time{}
	s.ensure(ctx, 6, 0)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("retry missing")
	}
	if s.running[6].api != "127.0.0.1:9000" {
		t.Fatal("missing endpoint")
	}
	cancel()
	s.wait()
	if s.running[6].api != "" || attempts != 2 {
		t.Fatal("stale endpoint")
	}
}
