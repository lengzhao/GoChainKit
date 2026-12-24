package node

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/cap/startup"
	"github.com/lengzhao/GoChainKit/core"
)

type Lifecycle = core.Lifecycle

// Resources already serving during startup can report failures that occurred
// while later resources were starting. This check must not block on workers.
type preReadyChecker interface{ PreReady() error }

// A local service failure can itself wrap a deadline during shutdown.
func pureCancellation(err error) bool {
	return replication.OnlyExpected(err, func(e error) bool {
		return e == context.Canceled || e == context.DeadlineExceeded
	})
}

// Worker must return promptly after cancellation. A nil return before shutdown
// is unexpected and stops the node just like a reported failure.
type Worker interface{ Run(context.Context) error }
type BoundHost interface {
	core.ConsensusHost
	core.LedgerBound
}
type RunnerConfig struct {
	ShutdownTimeout string `json:"shutdownTimeout"`
}
type RunnerDeps struct {
	Ledger    core.LedgerBound `json:"ledger"`
	Host      BoundHost        `json:"host"`
	Consensus core.Consensus   `json:"consensus"`
	Resources []core.Lifecycle `json:"resources,omitempty"`
	Workers   []Worker         `json:"workers,omitempty"`
}
type runner struct {
	used      atomic.Bool
	shutdown  time.Duration
	resources []Lifecycle
	workers   []Worker
}
type consensusWorker struct {
	consensus core.Consensus
	host      core.ConsensusHost
}

func (w consensusWorker) Run(ctx context.Context) error { return w.consensus.Run(ctx, w.host) }
func NewRunner(cfg RunnerConfig, d RunnerDeps) (core.Node, error) {
	if capability.IsNil(d.Ledger) || capability.IsNil(d.Host) || capability.IsNil(d.Consensus) {
		return nil, fmt.Errorf("node: ledger, host and consensus required")
	}
	if d.Ledger.LedgerID() == nil || d.Host.LedgerID() != d.Ledger.LedgerID() {
		return nil, core.ErrLedgerMismatch
	}
	timeout := 5 * time.Second
	if cfg.ShutdownTimeout != "" {
		var err error
		timeout, err = time.ParseDuration(cfg.ShutdownTimeout)
		if err != nil || timeout <= 0 {
			return nil, fmt.Errorf("node: positive shutdown timeout required")
		}
	}
	resources := append([]Lifecycle(nil), d.Resources...)
	if resource, ok := d.Ledger.(Lifecycle); ok {
		explicit := false
		for _, r := range resources {
			if r != nil && reflect.TypeOf(r).Comparable() && r == resource {
				explicit = true
			}
		}
		if !explicit {
			resources = append([]Lifecycle{resource}, resources...)
		}
	}
	for _, r := range resources {
		if capability.IsNil(r) || !reflect.TypeOf(r).Comparable() {
			return nil, fmt.Errorf("node: resource must have comparable nonnil identity")
		}
	}
	for _, r := range resources {
		if bound, ok := r.(core.LedgerBound); ok && bound.LedgerID() != d.Ledger.LedgerID() {
			return nil, core.ErrLedgerMismatch
		}
	}
	workers := []Worker{consensusWorker{d.Consensus, d.Host}}
	for _, w := range d.Workers {
		if capability.IsNil(w) {
			return nil, fmt.Errorf("node: nil worker")
		}
		if bound, ok := w.(core.LedgerBound); ok && bound.LedgerID() != d.Ledger.LedgerID() {
			return nil, core.ErrLedgerMismatch
		}
		workers = append(workers, w)
	}
	return &runner{shutdown: timeout, resources: resources, workers: workers}, nil
}
func (r *runner) Run(ctx context.Context) error { return r.RunReady(ctx, nil) }

// RunReady signals availability after all resources start and withdraws
// it before stopping them, including on a worker failure.
func (r *runner) RunReady(ctx context.Context, ready func(bool)) (out error) {
	if !r.used.CompareAndSwap(false, true) {
		return fmt.Errorf("node: runtime is single use")
	}
	if err := ctx.Err(); err != nil {
		return nil
	}
	// A later dynamic adoption starts a new admission cycle.
	if g := startup.From(ctx); g == nil || g.Ready() {
		ctx = startup.WithGroup(ctx, 1)
	}
	gate := startup.From(ctx)
	started := []Lifecycle{}
	seen := map[Lifecycle]bool{}
	defer func() {
		gate.Fail(out)
		stopCtx, cancel := context.WithTimeout(context.Background(), r.shutdown)
		defer cancel()
		for i := len(started) - 1; i >= 0; i-- {
			out = errors.Join(out, started[i].Stop(stopCtx))
		}
	}()
	for _, resource := range r.resources {
		if seen[resource] {
			continue
		}
		seen[resource] = true
		if err := resource.Start(ctx); err != nil {
			return fmt.Errorf("node start: %w", err)
		}
		started = append(started, resource)
	}
	for _, resource := range started {
		if checker, ok := resource.(preReadyChecker); ok {
			if err := checker.PreReady(); err != nil {
				return fmt.Errorf("node start: %w", err)
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := gate.Arrive(ctx); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	if ready != nil {
		ready(true)
		defer ready(false)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, len(r.workers))
	for _, worker := range r.workers {
		go func(w Worker) { results <- w.Run(runCtx) }(worker)
	}
	remaining := len(r.workers)
	for remaining > 0 {
		select {
		case err := <-results:
			remaining--
			if runCtx.Err() == nil {
				if err == nil {
					err = fmt.Errorf("node: worker exited unexpectedly")
				}
				out = errors.Join(out, err)
				cancel()
			} else if err != nil && !pureCancellation(err) {
				out = errors.Join(out, err)
			}
		case <-ctx.Done():
			cancel()
			ctx = context.WithoutCancel(ctx)
		}
	}
	return out
}
