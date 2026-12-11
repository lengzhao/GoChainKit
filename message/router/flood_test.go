package router

import (
	"context"
	"sync"
	"testing"
)

func TestFloodIsBoundedAndOtherPeerRecovers(t *testing.T) {
	n := &loopNetwork{}
	r, err := New(Config{MaxConcurrent: 8, MaxPerPeer: 1}, Deps{Network: n})
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	if _, err = r.Register("flood/v1", func(_ context.Context, from string, _ []byte) ([]byte, error) {
		if from == "flooder" {
			close(entered)
			<-release
		}
		return []byte("ok"), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { releaseOnce.Do(func() { close(release) }); _ = r.Stop(context.Background()) }()
	first := make(chan error, 1)
	go func() { _, e := r.Request(context.Background(), "flooder", "flood/v1", nil); first <- e }()
	<-entered
	var wg sync.WaitGroup
	for range 128 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, e := r.Request(context.Background(), "flooder", "flood/v1", nil); e == nil {
				t.Error("flood request bypassed peer limit")
			}
		}()
	}
	wg.Wait()
	if out, e := r.Request(context.Background(), "other", "flood/v1", nil); e != nil || string(out) != "ok" {
		t.Fatalf("other peer blocked: %q %v", out, e)
	}
	releaseOnce.Do(func() { close(release) })
	if err = <-first; err != nil {
		t.Fatal(err)
	}
	if out, e := r.Request(context.Background(), "other", "flood/v1", nil); e != nil || string(out) != "ok" {
		t.Fatalf("router did not recover: %q %v", out, e)
	}
}
