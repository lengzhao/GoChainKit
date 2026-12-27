package settlement

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	q "github.com/lengzhao/GoChainKit/contract/buildqueue"
	"github.com/lengzhao/GoChainKit/contract/compiler"
	"math"
	"os"
	"testing"
	"time"
)

func publication(id, src string) Publication {
	return Publication{id, id, q.Record{Attempt: id, Source: src, Key: q.Key{Profile: q.Profile{Compiler: "c", Runtime: "r"}, SourceSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(src)))}}, 100, Limits{1, 65536}}
}
func TestEmptyAndAtomic(t *testing.T) {
	p := publication("z", "src")
	zero := uint64(0)
	if _, e := Schedule(p, &zero); e == nil {
		t.Fatal("zero")
	}
	p.Height = math.MaxUint64 - 29
	if _, e := Schedule(p, nil); e == nil {
		t.Fatal("overflow")
	}
	p.Height = 100
	z, _ := Schedule(p, nil)
	p = publication("a", "src")
	p.Height = 120
	d := uint64(10)
	a, _ := Schedule(p, &d)
	b := New(130)
	l := Limits{2, 131072}
	if b.Add(z, l) != nil || b.Add(a, Limits{1, l.ABI}) != ErrQuota || b.Add(a, Limits{2, l.ABI - 1}) != ErrQuota || b.Add(a, l) != nil || b.Add(a, l) != ErrInvalid {
		t.Fatal("reservation")
	}
	var order string
	missing := true
	resolve := func(r q.Record) (q.Result, Code, error) {
		order += r.Attempt
		if missing && r.Attempt == "z" {
			return q.Result{}, Policy, q.ErrUnavailable
		}
		return q.Result{}, Syntax, nil
	}
	idx := Index{}
	if idx.Insert(z, l) != nil || idx.Insert(a, l) != nil {
		t.Fatal("index")
	}
	if out, e := idx.Settle(129, resolve); e != nil || len(out) != 0 || order != "" {
		t.Fatal("early")
	}
	if _, e := b.Prepare(131, resolve); e == nil {
		t.Fatal("late")
	}
	if out, e := idx.Settle(130, resolve); !errors.Is(e, q.ErrUnavailable) || out != nil || order != "az" {
		t.Fatal(out, e, order)
	}
	missing = false
	out, e := idx.Settle(130, resolve)
	if e != nil || len(out) != 2 || out[0].Pending != a || out[1].Rejection != Syntax || len(idx) != 0 || order != "azaz" {
		t.Fatal("empty block replay")
	}
	if _, e = b.Prepare(130, func(q.Record) (q.Result, Code, error) { return q.Result{}, 99, nil }); e == nil {
		t.Fatal("unknown")
	}
}

type worker []byte

func (w worker) Build(context.Context, q.Profile, string) ([]byte, error) {
	return append([]byte(nil), w...), nil
}
func TestBranch(t *testing.T) {
	src, e := os.ReadFile("../compiler/testdata/counter.contract")
	if e != nil {
		t.Fatal(e)
	}
	pkg, _, e := compiler.CompileSource(t.Context(), string(src), t.TempDir(), nil)
	if e != nil {
		t.Fatal(e)
	}
	queue, e := q.New(q.Config{Workers: 1, MaxRecords: 2, MaxSourceBytes: 1 << 20, Timeout: time.Second, Retry: time.Millisecond}, q.Deps{Builder: worker(pkg)})
	if e != nil {
		t.Fatal(e)
	}
	go queue.Run(t.Context())
	resolve := func(r q.Record) (q.Result, Code, error) { v, e := queue.Lookup(r); return v, 0, e }
	var old *Batch
	for _, id := range []string{"old", "new"} {
		p, _ := Schedule(publication(id, string(src)), nil)
		b := New(130)
		if b.Add(p, p.Reserve) != nil || queue.Reconcile([]q.Record{p.Job}) != nil {
			t.Fatal("branch")
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			out, e := b.Prepare(130, resolve)
			if e == nil {
				if len(out) != 1 || out[0].Pending.TxID != id || out[0].Rejection != 0 || len(out[0].ABI) == 0 {
					t.Fatal("activation")
				}
				break
			}
			if !errors.Is(e, q.ErrUnavailable) || time.Now().After(deadline) {
				t.Fatal(e)
			}
			time.Sleep(time.Millisecond)
		}
		if old != nil {
			if _, e := old.Prepare(130, resolve); e == nil {
				t.Fatal("orphan")
			}
		}
		if _, e := b.Prepare(130, func(r q.Record) (q.Result, Code, error) { v, c, e := resolve(r); v.Manifest = "bad"; return v, c, e }); !errors.Is(e, q.ErrMismatch) {
			t.Fatal(e)
		}
		old = b
	}
}
