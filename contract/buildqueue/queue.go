// Package buildqueue maintains disposable local compilation state.
package buildqueue

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	vm "github.com/lengzhao/vm/cap/artifact"
	cc "github.com/lengzhao/vm/cap/compiler"
	"sync"
	"time"
)

type Profile struct{ Compiler, Runtime string }
type Key struct {
	Profile
	SourceSHA256 string
}
type Proof struct{ Linked, Manifest, ABI, Gas string }

// Attempt must uniquely encode chain, shard, address and publication transaction.
type Record struct {
	Attempt   string
	Key       Key
	Source    string
	Confirmed Proof
}
type Result struct {
	Proof
	Package, ABIBytes []byte
}
type Builder interface {
	Build(context.Context, Profile, string) ([]byte, error)
}
type Deps struct{ Builder Builder }
type Config struct {
	Workers, MaxRecords, MaxSourceBytes int
	Timeout, Retry                      time.Duration
}

var ErrUnavailable = errors.New("local compilation unavailable")
var ErrMismatch = errors.New("artifact digest mismatch")

type job struct {
	source   string
	cancel   context.CancelFunc
	next     time.Time
	result   Result
	hash     [32]byte
	err      error
	rejected bool
}
type Queue struct {
	mu      sync.Mutex
	cfg     Config
	builder Builder
	records map[string]Record
	jobs    map[Key]*job
	order   []Key
	wake    chan struct{}
	running bool
	changed chan struct{}
}

func New(c Config, d Deps) (*Queue, error) {
	if c.Workers <= 0 || c.MaxRecords < c.Workers || c.MaxSourceBytes <= 0 || c.Timeout <= 0 || c.Retry <= 0 || d.Builder == nil {
		return nil, errors.New("invalid compilation settings")
	}
	return &Queue{changed: make(chan struct{}), cfg: c, builder: d.Builder, wake: make(chan struct{}, 1)}, nil
}
func (q *Queue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}
func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

// Reconcile replaces the entire working set in caller-supplied priority order.
// Pass only Pending records and Active artifacts needed for replay or execution.
func (q *Queue) Reconcile(rs []Record) error {
	if len(rs) > q.cfg.MaxRecords {
		return errors.New("working set too large")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.replace(rs)
}

// Prefetch never waits for capacity. Authoritative Reconcile takes priority.
func (q *Queue) Prefetch(r Record) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.records[r.Attempt]; ok || len(q.records) >= q.cfg.MaxRecords {
		return
	}
	if !q.valid(r) {
		return
	}
	if q.records == nil {
		q.records = make(map[string]Record)
		q.jobs = make(map[Key]*job)
	}
	q.records[r.Attempt] = r
	if q.jobs[r.Key] == nil {
		q.jobs[r.Key] = &job{source: r.Source}
		q.order = append(q.order, r.Key)
		q.signal()
	}
}

func (q *Queue) valid(r Record) bool {
	return r.Attempt != "" && r.Key.Compiler != "" && r.Key.Runtime != "" && len(r.Source) > 0 && len(r.Source) <= q.cfg.MaxSourceBytes && digest([]byte(r.Source)) == r.Key.SourceSHA256
}
func (q *Queue) replace(rs []Record) error {
	records := make(map[string]Record, len(rs))
	for _, r := range rs {
		if !q.valid(r) || records[r.Attempt].Attempt != "" {
			return errors.New("invalid compilation record")
		}
		records[r.Attempt] = r
	}
	jobs := make(map[Key]*job)
	var order []Key
	for _, r := range rs {
		k := r.Key
		if jobs[k] != nil {
			continue
		}
		j := q.jobs[k]
		if j == nil {
			j = &job{source: r.Source}
		}
		jobs[k] = j
		order = append(order, k)
	}
	for k, j := range q.jobs {
		if jobs[k] == nil && j.cancel != nil {
			j.cancel()
		}
	}
	q.notify()
	q.records, q.jobs, q.order = records, jobs, order
	q.signal()
	return nil
}
func (q *Queue) Clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for k, j := range q.jobs {
		if j.cancel != nil {
			j.cancel()
		}
		q.notify()
		q.jobs[k] = &job{source: j.source}
	}
	q.signal()
}

// Lookup never waits for a compiler. Errors must stop dependent validation.
func (q *Queue) Lookup(r Record) (Result, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if current, ok := q.records[r.Attempt]; !ok || current != r {
		return Result{}, ErrUnavailable
	}
	return q.lookup(r)
}

func (q *Queue) notify() {
	close(q.changed)
	q.changed = make(chan struct{})
}

// Await rebuilds a missing attempt after restart. Pending and active views
// share a job, but the caller's proof always controls validation.
func (q *Queue) Await(ctx context.Context, r Record) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	q.Prefetch(r)
	ctx, cancel := context.WithTimeout(ctx, q.cfg.Timeout)
	defer cancel()
	for {
		q.mu.Lock()
		stored, ok := q.records[r.Attempt]
		stored.Confirmed = r.Confirmed
		if !ok || stored != r {
			q.mu.Unlock()
			return Result{}, ErrUnavailable
		}
		v, err := q.lookup(r)
		changed := q.changed
		q.mu.Unlock()
		if !errors.Is(err, ErrUnavailable) {
			return v, err
		}
		select {
		case <-ctx.Done():
			return Result{}, errors.Join(err, ctx.Err())
		case <-changed:
		}
	}
}

func (q *Queue) lookup(r Record) (Result, error) {

	j := q.jobs[r.Key]
	v := j.result
	if j.rejected {
		if r.Confirmed != (Proof{}) {
			return Result{}, ErrMismatch
		}
		return Result{}, j.err
	}
	if v.Package == nil {
		return Result{}, errors.Join(ErrUnavailable, j.err)
	}
	if sha256.Sum256(v.Package) != j.hash || digest(v.ABIBytes) != v.ABI || r.Confirmed != (Proof{}) && v.Proof != r.Confirmed {
		j.result = Result{}
		j.err = ErrMismatch
		j.next = time.Now().Add(q.cfg.Retry)
		q.signal()
		return Result{}, ErrMismatch
	}
	v.Package = append([]byte(nil), v.Package...)
	v.ABIBytes = append([]byte(nil), v.ABIBytes...)
	return v, nil
}

// Run blocks until cancellation and drains all workers before returning.
func (q *Queue) Run(ctx context.Context) error {
	q.mu.Lock()
	if q.running {
		q.mu.Unlock()
		return errors.New("already running")
	}
	q.running = true
	q.mu.Unlock()
	var wg sync.WaitGroup
	for range q.cfg.Workers {
		wg.Go(func() {
			tick := time.NewTicker(q.cfg.Retry)
			defer tick.Stop()
			for ctx.Err() == nil {
				if q.step(ctx) {
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				case <-q.wake:
				}
			}
		})
	}
	wg.Wait()
	q.mu.Lock()
	q.notify()
	q.running = false
	q.mu.Unlock()
	return ctx.Err()
}
func (q *Queue) step(parent context.Context) bool {
	q.mu.Lock()
	for _, k := range q.order {
		j := q.jobs[k]
		if j.rejected || j.cancel != nil || j.result.Package != nil || time.Now().Before(j.next) {
			continue
		}
		ctx, cancel := context.WithTimeout(parent, q.cfg.Timeout)
		j.cancel = cancel
		q.mu.Unlock()
		q.signal()
		pkg, err := q.builder.Build(ctx, k.Profile, j.source)
		var v Result
		if err == nil {
			v, err = decode(pkg)
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		cancel()
		q.mu.Lock()
		if q.jobs[k] == j {
			q.notify()
			j.cancel = nil
			j.err = err
			switch cc.Classify(err) {
			case cc.SourceSyntax, cc.SourceType, cc.SourcePolicy:
				j.rejected = true
			}
			if err != nil {
				j.next = time.Now().Add(q.cfg.Retry)
			} else {
				j.result = v
				j.hash = sha256.Sum256(pkg)
			}
		}
		q.mu.Unlock()
		return true
	}
	q.mu.Unlock()
	return false
}
func decode(pkg []byte) (Result, error) {
	meta, code, err := artifact.Split(pkg)
	if err != nil {
		return Result{}, fmt.Errorf("invalid worker output: %v", err)
	}
	var a vm.Artifact
	if wirecodec.Unmarshal(meta, &a) != nil || a.Manifest == nil || a.ABI == nil || a.ABI.Version != 3 || digest(code) != a.Manifest.BinarySHA256 {
		return Result{}, ErrMismatch
	}
	b, err := json.Marshal(a.ABI)
	if err != nil {
		return Result{}, err
	}
	m := a.Manifest
	p := Proof{m.Build.SourceSHA256, a.ManifestSHA256, digest(b), m.GasProfileSHA256}
	if !artifact.ValidDigest(p.Linked) || !artifact.ValidDigest(p.Manifest) || !artifact.ValidDigest(p.Gas) {
		return Result{}, ErrMismatch
	}
	return Result{p, pkg, b}, nil
}

// VerifyResult checks that the supplied proof and ABI match the worker package.
// The trusted queue binds that package to the requested source and profile.
func VerifyResult(v Result) error {
	decoded, err := decode(v.Package)
	if err != nil {
		return err
	}
	if decoded.Proof != v.Proof || !bytes.Equal(decoded.ABIBytes, v.ABIBytes) {
		return ErrMismatch
	}
	return nil
}
