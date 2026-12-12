package router

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// The router forwards the network-supplied sender rather than any frame bytes.
func TestHandlerReceivesAuthenticatedSender(t *testing.T) {
	n := &loopNetwork{}
	r, _ := New(Config{}, Deps{Network: n})
	r.Register("who/v1", func(_ context.Context, from string, _ []byte) ([]byte, error) { return []byte(from), nil })
	r.Start(context.Background())
	defer r.Stop(context.Background())
	out, e := r.Request(context.Background(), "peer-a", "who/v1", []byte("peer-b"))
	if e != nil || string(out) != "peer-a" {
		t.Fatal(string(out), e)
	}
	if _, e = r.dispatch(context.Background(), "", []byte{0, 6, 'w', 'h', 'o', '/', 'v', '1'}); e == nil {
		t.Fatal("anonymous sender accepted")
	}
}

// One sender cannot occupy more than MaxPerPeer inbound slots, while another
// sender is still served.
func TestPerPeerInboundLimit(t *testing.T) {
	n := &loopNetwork{}
	r, e := New(Config{MaxConcurrent: 8, MaxPerPeer: 1}, Deps{Network: n})
	if e != nil {
		t.Fatal(e)
	}
	entered, release := make(chan struct{}, 4), make(chan struct{})
	r.Register("hold/v1", func(ctx context.Context, from string, _ []byte) ([]byte, error) {
		if from == "greedy" {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []byte("ok"), nil
	})
	r.Start(context.Background())
	defer r.Stop(context.Background())
	first := make(chan error, 1)
	go func() { _, e := r.Request(context.Background(), "greedy", "hold/v1", nil); first <- e }()
	<-entered
	if _, e := r.Request(context.Background(), "greedy", "hold/v1", nil); e == nil {
		t.Fatal("per-peer limit bypassed")
	}
	if out, e := r.Request(context.Background(), "polite", "hold/v1", nil); e != nil || string(out) != "ok" {
		t.Fatal("other sender starved:", string(out), e)
	}
	close(release)
	if e := <-first; e != nil {
		t.Fatal(e)
	}
	// The slot is returned after completion.
	go func() { <-entered }()
	if _, e := r.Request(context.Background(), "greedy", "hold/v1", nil); e != nil {
		t.Fatal("slot not released:", e)
	}
	if _, e := New(Config{MaxConcurrent: 2, MaxPerPeer: 3}, Deps{Network: n}); e == nil {
		t.Fatal("per-peer limit above total accepted")
	}
}

type peersNetwork struct {
	loopNetwork
	peers []string
	mu    sync.Mutex
	seen  map[string][]byte
}

func (n *peersNetwork) Peers() []string { return append([]string(nil), n.peers...) }
func (n *peersNetwork) Request(_ context.Context, peer string, b []byte) ([]byte, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if peer == "down" {
		return nil, errors.New("unreachable")
	}
	n.seen[peer] = append([]byte(nil), b...)
	return nil, nil
}
func TestBroadcastFansOutAndCountsFailures(t *testing.T) {
	n := &peersNetwork{peers: []string{"a", "b", "down"}, seen: map[string][]byte{}}
	r, _ := New(Config{MaxBytes: 16}, Deps{Network: n})
	if _, e := r.Broadcast(context.Background(), "announce/v1", nil); e == nil {
		t.Fatal("broadcast before start accepted")
	}
	r.Start(context.Background())
	res, e := r.Broadcast(context.Background(), "announce/v1", []byte("x"))
	if e != nil || res.Delivered != 2 || res.Failed != 1 {
		t.Fatal(res, e)
	}
	if len(n.seen) != 2 || string(n.seen["a"][2:]) != "announce/v1x" {
		t.Fatalf("unexpected deliveries %q", n.seen)
	}
	if _, e = r.Broadcast(context.Background(), "announce/v1", make([]byte, 17)); e == nil {
		t.Fatal("oversize broadcast accepted")
	}
	if _, e = r.Broadcast(context.Background(), "bad route", nil); e == nil {
		t.Fatal("invalid route accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r.Stop(ctx)
	if _, e = r.Broadcast(context.Background(), "announce/v1", nil); e == nil {
		t.Fatal("broadcast after stop accepted")
	}
}
