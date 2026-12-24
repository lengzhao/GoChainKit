package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
)

type fnNode func(context.Context) error

func (f fnNode) Run(ctx context.Context) error { return f(ctx) }

func waitDone(ctx context.Context) error { <-ctx.Done(); return nil }

func TestGroupStopsEveryNodeWithTheFirst(t *testing.T) {
	boom := errors.New("boom")
	stopped := make(chan struct{})
	g, e := NewGroup(struct{}{}, GroupDeps{Nodes: []core.Node{
		fnNode(func(ctx context.Context) error { <-ctx.Done(); close(stopped); return nil }),
		fnNode(func(context.Context) error { return boom }),
	}})
	if e != nil {
		t.Fatal(e)
	}
	if e := g.Run(context.Background()); !errors.Is(e, boom) {
		t.Fatalf("group error %v", e)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("other node kept running")
	}
	// Cancellation is a clean stop; an early nil return is not.
	ctx, cancel := context.WithCancel(context.Background())
	g, _ = NewGroup(struct{}{}, GroupDeps{Nodes: []core.Node{fnNode(waitDone), fnNode(waitDone)}})
	time.AfterFunc(10*time.Millisecond, cancel)
	if e := g.Run(ctx); e != nil {
		t.Fatal(e)
	}
	g, _ = NewGroup(struct{}{}, GroupDeps{Nodes: []core.Node{fnNode(waitDone), fnNode(func(context.Context) error { return nil })}})
	if e := g.Run(context.Background()); e == nil {
		t.Fatal("unexpected stop not reported")
	}
	if _, e := NewGroup(struct{}{}, GroupDeps{}); e == nil {
		t.Fatal("empty group")
	}
}

func TestGroupInternalDeadline(t *testing.T) {
	g, _ := NewGroup(struct{}{}, GroupDeps{Nodes: []core.Node{fnNode(func(context.Context) error { return context.DeadlineExceeded }), fnNode(waitDone)}})
	if err := g.Run(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost deadline: %v", err)
	}
}

func TestGroupRunnerShutdown(t *testing.T) {
	local := &replication.LocalServiceError{Cause: context.DeadlineExceeded}
	for _, cause := range []error{context.DeadlineExceeded, local} {
		ctx, cancel := context.WithCancel(t.Context())
		r := &runner{shutdown: time.Second, workers: []Worker{workerFunc(func(run context.Context) error {
			cancel()
			<-run.Done()
			return errors.Join(run.Err(), cause)
		})}}
		g, err := NewGroup(struct{}{}, GroupDeps{Nodes: []core.Node{r}})
		if err != nil {
			t.Fatal(err)
		}
		err = g.Run(ctx)
		if cause == local {
			if !errors.Is(err, local) || !errors.Is(err, context.Canceled) {
				t.Fatal("lost local failure during shutdown", err)
			}
		} else if err != nil {
			t.Fatal("ordinary cancellation", err)
		}
	}
}
