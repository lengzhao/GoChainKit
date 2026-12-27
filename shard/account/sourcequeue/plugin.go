package sourcequeue

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	q "github.com/lengzhao/GoChainKit/contract/buildqueue"
	"github.com/lengzhao/pluginkit"
)

type DockerConfig struct {
	Compiler string `json:"compiler"`
	Runtime  string `json:"runtime"`
}

type Config struct {
	Limit      int    `json:"limit"`
	Workers    int    `json:"workers"`
	MaxRecords int    `json:"maxRecords"`
	Timeout    string `json:"timeout"`
	Retry      string `json:"retry"`
}

type Deps struct {
	Builder q.Builder `json:"builder"`
}

func init() {
	pluginkit.Register("shard/account/docker", docker)
	pluginkit.Register("shard/account/buildqueue", open)
	pluginkit.Register("shard/account/sourcequeue", func(_ struct{}, d Resolver) (*Resolver, error) { return &d, nil })
}

func docker(c DockerConfig) (q.Builder, error) {
	image := os.Getenv("GCK_WORKER")
	p := q.Profile{Compiler: c.Compiler, Runtime: c.Runtime}
	if !q.ValidWorker(p, image) {
		return nil, fmt.Errorf("sourcequeue requires compiler/runtime digests and pinned GCK_WORKER image ID")
	}
	return q.Docker{p: image}, nil
}

// The node starts the queue before ledger recovery. Offline graphs never run it.
type managed struct {
	Queue
	run    func(context.Context) error
	cancel context.CancelFunc
	done   chan struct{}
}

func open(c Config, d Deps) (*managed, error) {
	timeout, err := time.ParseDuration(c.Timeout)
	if err != nil {
		return nil, fmt.Errorf("sourcequeue timeout: %w", err)
	}
	retry, err := time.ParseDuration(c.Retry)
	if err != nil {
		return nil, fmt.Errorf("sourcequeue retry: %w", err)
	}
	queue, err := q.New(q.Config{Workers: c.Workers, MaxRecords: c.MaxRecords, MaxSourceBytes: c.Limit, Timeout: timeout, Retry: retry}, q.Deps{Builder: d.Builder})
	if err != nil {
		return nil, err
	}
	return &managed{Queue: queue, run: queue.Run}, nil
}

func (m *managed) Start(ctx context.Context) error {
	if m.done != nil {
		return fmt.Errorf("sourcequeue already started")
	}
	ctx, m.cancel = context.WithCancel(ctx)
	m.done = make(chan struct{})
	go func() { defer close(m.done); m.run(ctx) }()
	return nil
}

func (m *managed) Stop(ctx context.Context) error {
	if m.cancel == nil {
		return nil
	}
	m.cancel()
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s Resolver) Capabilities() []capability.Entry {
	return []capability.Entry{{Dependency: "worker", Capability: "source.compile", Status: capability.Enabled}, {Dependency: "resolver", Capability: "source.settle", Status: capability.Enabled}, {Dependency: "resolver", Capability: "source.load", Status: capability.Enabled}}
}
