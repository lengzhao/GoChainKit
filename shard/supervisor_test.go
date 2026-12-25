package shard

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/replication"
)

func TestSupervisorRetryAndStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempts := 0
	started := make(chan struct{})
	s := newSupervisor(Expand{P2P: "/ip4/127.0.0.1/tcp/8000", API: "127.0.0.1:9000"}, func(ctx context.Context, id uint64, ep Endpoint, running func(bool)) error {
		attempts++
		if attempts == 1 {
			return errors.New("open failed")
		}
		running(true)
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
	if err := s.wait(); err != nil {
		t.Fatal(err)
	}
	if s.running[6].api != "" || attempts != 2 {
		t.Fatal("stale endpoint")
	}
}

func TestSupervisorShutdownError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failure := errors.New("close failed")
	started := make(chan struct{})
	s := newSupervisor(Expand{P2P: "/ip4/127.0.0.1/tcp/8000", API: "127.0.0.1:9000"}, func(ctx context.Context, _ uint64, _ Endpoint, _ func(bool)) error {
		close(started)
		<-ctx.Done()
		return errors.Join(ctx.Err(), failure)
	})
	s.ensure(ctx, 6, 0)
	<-started
	cancel()
	if err := s.wait(); !errors.Is(err, failure) {
		t.Fatalf("lost close failure: %v", err)
	}
	if !errors.Is(s.running[6].err, failure) {
		t.Fatal("lost shutdown error")
	}
}

func TestSupervisorLocalCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fault := &replication.LocalServiceError{Cause: context.Canceled}
	s := newSupervisor(Expand{P2P: "/ip4/127.0.0.1/tcp/8000", API: "127.0.0.1:9000"}, func(ctx context.Context, _ uint64, _ Endpoint, ready func(bool)) error {
		ready(true)
		cancel()
		return errors.Join(ctx.Err(), fault)
	})
	s.ensure(ctx, 2, 0)
	if err := s.wait(); !errors.Is(err, fault) || s.running[2].api != "" {
		t.Fatalf("shutdown=%v api=%q", err, s.running[2].api)
	}
}
