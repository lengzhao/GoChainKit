package buildqueue

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/contract/compiler"
	"github.com/lengzhao/vm/cap/abi"
	cc "github.com/lengzhao/vm/cap/compiler"
)

type build func(context.Context, Profile, string) ([]byte, error)

func (f build) Build(c context.Context, p Profile, s string) ([]byte, error) { return f(c, p, s) }
func start(t *testing.T, b Builder, r ...Record) *Queue {
	q, e := New(Config{2, 4, 1 << 20, time.Second, 10 * time.Millisecond}, Deps{b})
	if e != nil {
		t.Fatal(e)
	}
	if e = q.Reconcile(r); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- q.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if !errors.Is(<-done, context.Canceled) {
			t.Error("shutdown")
		}
	})
	return q
}
func ready(t *testing.T, q *Queue, r Record) Result {
	end := time.Now().Add(3 * time.Second)
	for {
		v, e := q.Lookup(r)
		if e == nil {
			return v
		}
		if time.Now().After(end) {
			t.Fatal(e)
		}
		time.Sleep(time.Millisecond)
	}
}
func TestRecovery(t *testing.T) {
	if abi.SchemaVersion != 3 {
		t.Skip("V05 required")
	}
	src, e := os.ReadFile("../compiler/testdata/counter.contract")
	if e != nil {
		t.Fatal(e)
	}
	pkg, preview, e := compiler.CompileSource(t.Context(), string(src), t.TempDir(), nil)
	if e != nil {
		t.Fatal(e)
	}
	r := Record{"a", Key{Profile{"c", "r"}, digest(src)}, string(src), Proof{}}
	s := r
	s.Attempt = "b"
	var calls, successes atomic.Int32
	var installed atomic.Bool
	b := build(func(ctx context.Context, p Profile, src string) ([]byte, error) {
		calls.Add(1)
		if !installed.Load() {
			return Docker{}.Build(ctx, p, src)
		}
		successes.Add(1)
		return append([]byte(nil), pkg...), nil
	})
	q := start(t, b, r, s)
	for end := time.Now().Add(time.Second); calls.Load() < 2; {
		if time.Now().After(end) {
			t.Fatal("no retry")
		}
		time.Sleep(time.Millisecond)
	}
	if _, e = q.Lookup(r); !errors.Is(e, ErrUnavailable) {
		t.Fatal(e)
	}
	n := calls.Load()
	installed.Store(true)
	v := ready(t, q, r)
	ready(t, q, s)
	if successes.Load() != 1 || v.Linked != preview.LinkedSHA256 || v.ABI != preview.ABISHA256 {
		t.Fatalf("calls %d/%d proof %+v preview %s %s", calls.Load(), n, v.Proof, preview.LinkedSHA256, preview.ABISHA256)
	}
	v.Package[0]++
	ready(t, q, r)
	q.Clear()
	ready(t, q, r)
	q.mu.Lock()
	q.jobs[r.Key].result.Package[0]++
	q.mu.Unlock()
	if _, e = q.Lookup(r); !errors.Is(e, ErrMismatch) {
		t.Fatal(e)
	}
	ready(t, q, r)
	s.Confirmed = v.Proof
	if e = q.Reconcile([]Record{s}); e != nil {
		t.Fatal(e)
	}
	if _, e = q.Lookup(r); !errors.Is(e, ErrUnavailable) {
		t.Fatal(e)
	}
	ready(t, start(t, b, s), s)
	s.Confirmed.Gas = "bad"
	if e = q.Reconcile([]Record{s}); e != nil {
		t.Fatal(e)
	}
	if _, e = q.Lookup(s); !errors.Is(e, ErrMismatch) {
		t.Fatal(e)
	}
}
func TestCancel(t *testing.T) {
	r := Record{"x", Key{Profile{"c", "r"}, digest([]byte("s"))}, "s", Proof{}}
	began, done := make(chan struct{}), make(chan struct{})
	q := start(t, build(func(ctx context.Context, _ Profile, _ string) ([]byte, error) {
		close(began)
		<-ctx.Done()
		close(done)
		return nil, ctx.Err()
	}), r)
	<-began
	if e := q.Reconcile(nil); e != nil {
		t.Fatal(e)
	}
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("orphan still running")
	}
	w := limited{limit: 1}
	if _, e := w.Write([]byte("xx")); e == nil {
		t.Fatal("limit")
	}
}

func TestTimeoutAndBounds(t *testing.T) {
	r := Record{"x", Key{Profile{"c", "r"}, digest([]byte("s"))}, "s", Proof{}}
	q, e := New(Config{1, 1, 1, time.Millisecond, time.Millisecond}, Deps{build(func(ctx context.Context, _ Profile, _ string) ([]byte, error) { <-ctx.Done(); return nil, nil })})
	if e != nil {
		t.Fatal(e)
	}
	if q.Reconcile([]Record{r, r}) == nil {
		t.Fatal("accepted overflow")
	}
	if e = q.Reconcile([]Record{r}); e != nil {
		t.Fatal(e)
	}
	q.step(t.Context())
	if _, e = q.Lookup(r); !errors.Is(e, context.DeadlineExceeded) || !errors.Is(e, ErrUnavailable) {
		t.Fatal(e)
	}
}

func TestAwaitColdAttempt(t *testing.T) {
	r := Record{"x", Key{Profile{"c", "r"}, digest([]byte("s"))}, "s", Proof{}}
	var calls atomic.Int32
	diagnostic := &cc.SourceError{Code: cc.SourcePolicy, Cause: errors.New("invalid source")}
	q := start(t, build(func(context.Context, Profile, string) ([]byte, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("temporary local failure")
		}
		return nil, diagnostic
	}))
	for range 2 {
		if _, err := q.Await(t.Context(), r); err != diagnostic {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 {
		t.Fatal(calls.Load())
	}
	r.Confirmed.Gas = "unexpected"
	if _, err := q.Await(t.Context(), r); !errors.Is(err, ErrMismatch) {
		t.Fatal(err)
	}
}

func TestAwaitCancellation(t *testing.T) {
	r := Record{"x", Key{Profile{"c", "r"}, digest([]byte("s"))}, "s", Proof{}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q := start(t, build(func(worker context.Context, _ Profile, _ string) ([]byte, error) {
		cancel()
		<-worker.Done()
		return nil, worker.Err()
	}))
	if _, err := q.Await(ctx, r); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
