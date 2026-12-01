package application

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/pluginkit/app/launch"
)

type waitingNode struct {
	stopped chan struct{}
	failure error
}

func (n *waitingNode) Run(ctx context.Context) error {
	defer close(n.stopped)
	<-ctx.Done()
	return n.failure
}

type addresses []string

func (a addresses) Addresses() []string { return a }

func TestMainReportsAddressesOnceAndWaitsForNode(t *testing.T) {
	n := &waitingNode{stopped: make(chan struct{})}
	m, err := New(struct{}{}, Deps{Node: n, Networks: []AddressProvider{addresses{"/ip4/127.0.0.1/tcp/1234"}}, APIs: []AddressProvider{addresses{"http://127.0.0.1:8080"}}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	m.SetInvocation(launch.Invocation{Out: &out})
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if err := m.Run(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-n.stopped:
	default:
		t.Fatal("main returned before node stopped")
	}
	for _, line := range []string{"Listening: /ip4/127.0.0.1/tcp/1234\n", "API: http://127.0.0.1:8080\n"} {
		if strings.Count(out.String(), line) != 1 {
			t.Fatalf("output %q", out.String())
		}
	}
	if m.out != nil {
		t.Fatal("borrowed stream retained after run")
	}
}

type failingOutput struct{ err error }

func (o failingOutput) Write([]byte) (int, error) { return 0, o.err }
func TestMainOutputFailureCancelsAndJoinsNodeFailure(t *testing.T) {
	writeErr, nodeErr := errors.New("output failed"), errors.New("node shutdown failed")
	n := &waitingNode{stopped: make(chan struct{}), failure: nodeErr}
	m, err := New(struct{}{}, Deps{Node: n, APIs: []AddressProvider{addresses{"http://127.0.0.1:8080"}}})
	if err != nil {
		t.Fatal(err)
	}
	m.SetInvocation(launch.Invocation{Out: failingOutput{writeErr}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = m.Run(ctx)
	if !errors.Is(err, writeErr) || !errors.Is(err, nodeErr) {
		t.Fatalf("lost errors: %v", err)
	}
}

// A node may fail after starting a service, whose Addresses remains populated
// during teardown. Returning from the node must not announce that stale address.
type stoppedNode struct{ failure error }

func (n stoppedNode) Run(context.Context) error { return n.failure }
func TestMainDoesNotAnnounceAddressesAfterNodeReturns(t *testing.T) {
	boom := errors.New("node start failed")
	m, err := New(struct{}{}, Deps{Node: stoppedNode{boom}, APIs: []AddressProvider{addresses{"http://127.0.0.1:8080"}}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	m.SetInvocation(launch.Invocation{Out: &out})
	if err := m.Run(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("node failure lost: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("announced stopped service: %q", out.String())
	}
}
