package shard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/replication"
)

type launchChild func(context.Context, uint64, Endpoint, func(bool)) error

type supervisor struct {
	mu       sync.Mutex
	expand   Expand
	launch   launchChild
	running  map[uint64]*nested
	workers  sync.WaitGroup
	shutdown error
}

func newSupervisor(ex Expand, launch launchChild) *supervisor {
	return &supervisor{expand: ex, launch: launch, running: make(map[uint64]*nested)}
}

func (s *supervisor) wait() error {
	s.workers.Wait()
	return s.shutdown
}

type nested struct {
	api     string
	err     error
	retry   time.Time
	stopped chan struct{}
}

// ensure is called by the single controller loop, which stops before wait.
func (s *supervisor) ensure(ctx context.Context, id uint64, ordinal int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	old := s.running[id]
	if old != nil && (old.err == nil || time.Now().Before(old.retry)) {
		return
	}
	ep, err := s.endpoint(ordinal)
	if err != nil {
		if old == nil {
			slog.Error("adopted shard cannot start", "shard", id, "error", err)
		}
		s.running[id] = &nested{err: err, retry: time.Now().Add(time.Minute)}
		return
	}
	n := &nested{stopped: make(chan struct{})}
	s.running[id] = n
	s.workers.Go(func() {
		defer close(n.stopped)
		err := s.launch(ctx, id, ep, func(ready bool) {
			s.mu.Lock()
			n.api = ""
			if ready && ctx.Err() == nil {
				n.api = ep.API
			}
			s.mu.Unlock()
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		n.api = ""
		if ctx.Err() != nil {
			if err != nil && !pureChildCancellation(err) {
				n.err = err
				s.shutdown = errors.Join(s.shutdown, fmt.Errorf("shard %d shutdown: %w", id, err))
			}
			return
		}
		if err == nil {
			err = fmt.Errorf("shard %d stopped", id)
		}
		n.err, n.retry = err, time.Now().Add(5*time.Second)
		slog.Error("adopted shard failed; retrying", "shard", id, "error", err)
	})
}

// endpoint derives the listen addresses and seeds of the k-th registered
// shard from the expansion bases.
func (x *supervisor) endpoint(k int) (Endpoint, error) {
	ex := x.expand
	if ex.P2P == "" || ex.API == "" {
		return Endpoint{}, fmt.Errorf("node has no expansion ports (expand.p2p, expand.api)")
	}
	p2p, e := offsetMultiaddr(ex.P2P, k)
	if e != nil {
		return Endpoint{}, e
	}
	api, e := offsetHostPort(ex.API, k)
	if e != nil {
		return Endpoint{}, e
	}
	seeds := []string{}
	for _, s := range ex.Seeds {
		o, e := offsetMultiaddr(s, k)
		if e != nil {
			return Endpoint{}, e
		}
		seeds = append(seeds, o)
	}
	return Endpoint{P2P: p2p, API: api, Seeds: seeds}, nil
}

// offsetMultiaddr adds k to the tcp port of /ip4/<host>/tcp/<port>[/...].
func offsetMultiaddr(a string, k int) (string, error) {
	parts := strings.Split(a, "/")
	if len(parts) < 5 || parts[3] != "tcp" {
		return "", fmt.Errorf("expansion address %q: want /ip4/<host>/tcp/<port>", a)
	}
	port, e := strconv.Atoi(parts[4])
	if e != nil || port+k > 65535 {
		return "", fmt.Errorf("expansion address %q: port out of range for offset %d", a, k)
	}
	parts[4] = strconv.Itoa(port + k)
	return strings.Join(parts, "/"), nil
}

func offsetHostPort(a string, k int) (string, error) {
	i := strings.LastIndex(a, ":")
	port, e := strconv.Atoi(a[i+1:])
	if i < 0 || e != nil || port+k > 65535 {
		return "", fmt.Errorf("expansion API %q: port out of range for offset %d", a, k)
	}
	return a[:i+1] + strconv.Itoa(port+k), nil
}

func pureChildCancellation(err error) bool {
	return replication.OnlyExpected(err, func(e error) bool { return e == context.Canceled || e == context.DeadlineExceeded })
}
