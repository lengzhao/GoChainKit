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

type Config struct {
	Compiler, Runtime string
	Limit             int
}
type managed struct {
	Resolver
	cancel context.CancelFunc
	done   chan struct{}
}

func init() { pluginkit.Register("shard/account/sourcequeue", open) }
func open(c Config) (*managed, error) {
	image := os.Getenv("GCK_WORKER")
	p := q.Profile{Compiler: c.Compiler, Runtime: c.Runtime}
	if !q.ValidWorker(p, image) {
		return nil, fmt.Errorf("sourcequeue requires compiler/runtime digests and pinned GCK_WORKER image ID")
	}
	queue, err := q.New(q.Config{Workers: 1, MaxRecords: 4096, MaxSourceBytes: c.Limit, Timeout: 90 * time.Second, Retry: time.Second}, q.Deps{Builder: q.Docker{p: image}})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &managed{Resolver{queue}, cancel, make(chan struct{})}
	go func() { defer close(m.done); queue.Run(ctx) }()
	return m, nil
}
func (m *managed) Close(ctx context.Context) error {
	m.cancel()
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (m *managed) Capabilities() []capability.Entry {
	return []capability.Entry{{Dependency: "worker", Capability: "source.compile", Status: capability.Enabled}, {Dependency: "resolver", Capability: "source.settle", Status: capability.Enabled}, {Dependency: "resolver", Capability: "source.load", Status: capability.Enabled}}
}
