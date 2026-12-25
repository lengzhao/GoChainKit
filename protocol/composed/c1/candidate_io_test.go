package c1

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/node"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

type candidateDB struct {
	storage.Database
	key       core.ID
	ns        string
	enabled   atomic.Bool
	hits      atomic.Int32
	fail      error
	afterMiss bool
}

type candidateReader struct {
	storage.Reader
	db      *candidateDB
	matched bool
}

func (db *candidateDB) View(ctx context.Context, fn func(storage.Reader) error) error {
	return db.Database.View(ctx, func(r storage.Reader) error {
		v := &candidateReader{Reader: r, db: db}
		err := fn(v)
		// A read-only transaction can fail on cleanup after a real miss.
		if db.afterMiss && v.matched && err == core.ErrNotFound {
			db.hits.Add(1)
			return errors.Join(err, db.fail)
		}
		return err
	})
}

func (r *candidateReader) Get(ns string, k []byte) ([]byte, error) {
	if r.db.enabled.Load() && ns == r.db.ns && core.ID(k) == r.db.key {
		r.matched = true
		if !r.db.afterMiss {
			r.db.hits.Add(1)
			return nil, r.db.fail
		}
	}
	return r.Reader.Get(ns, k)
}

func candidatePeers(t *testing.T, depth int) (src, dst *participant, high, low, head core.ID) {
	t.Helper()
	peers := map[string]*link{}
	src, dst = member(t, peers, 14), member(t, peers, 0)
	high = src.add(src.extend(src.add(src.genesis, false, src.tx(0)), 21, true), false)
	must(t, src.r.batch.Refresh(src.ctx))
	low = dst.extend(dst.genesis, 23, true)
	head = dst.extend(low, depth-23, false)
	must(t, dst.r.batch.Refresh(dst.ctx))
	if src.view().Best != high || dst.view().Best != low {
		t.Fatal("unexpected initial scores")
	}
	dst.reopen()
	return
}

func runCandidate(t *testing.T, dst *participant, ready func(bool)) (context.CancelFunc, <-chan error) {
	t.Helper()
	r, err := node.NewRunner(node.RunnerConfig{}, node.RunnerDeps{
		Ledger: dst.importer, Host: testHost{LedgerBound: dst.ledger}, Consensus: make(businessSignal),
		Resources: []core.Lifecycle{dst.r}, Workers: []node.Worker{dst.r},
	})
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- r.(interface {
			RunReady(context.Context, func(bool)) error
		}).RunReady(ctx, ready)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return cancel, done
}

func TestReactorCandidateIO(t *testing.T) {
	disk := errors.New("local read failure")
	for _, tc := range []struct {
		name  string
		depth int
		ns    string
		fail  error
	}{
		{"64", 64, "stateRoots", disk},
		{"65", 65, "stateRoots", disk},
		{"65-index", 65, "transactions", disk},
		{"65-mixed", 65, "stateRoots", errors.Join(context.Canceled, core.ErrInvalidTransaction, chain.ErrDependency,
			&chain.SideBranchError{Reason: chain.SideLimit}, core.ErrAlreadyCommitted, errCandidate, disk)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst, high, low, head := candidatePeers(t, tc.depth)
			db := dst.chainDB.db
			key := dst.genesis
			if tc.ns == "transactions" {
				key = src.tx(0).ID()
			}
			inj := &candidateDB{Database: db.Database, ns: tc.ns, key: key, fail: tc.fail}
			db.Database = inj
			var ready atomic.Bool
			_, done := runCandidate(t, dst, func(up bool) {
				ready.Store(up)
				if up {
					inj.enabled.Store(true)
				}
			})
			err := <-done
			db.Database = inj.Database
			var local *replication.LocalServiceError
			if !errors.As(err, &local) || !errors.Is(err, tc.fail) || !errors.Is(err, disk) || ready.Load() || inj.hits.Load() != 1 {
				t.Fatalf("reads=%d ready=%v runner=%v", inj.hits.Load(), ready.Load(), err)
			}
			dst.check(head, dst.genesis, false)
			if dst.view().Best != low || dst.r.batch.journal.hasHistory(high) {
				t.Fatal("failed verification promoted a candidate")
			}
			dst.reopen()
			must(t, dst.r.Start(dst.ctx))
			dst.pull(src)
			if dst.view().Best != high {
				t.Fatal("missing candidate after restart")
			}
			dst.check(head, dst.genesis, false)
			must(t, dst.r.batch.Accept(dst.ctx, dst.proof(t, Position{0, Precommit}, high)))
			must(t, dst.r.batch.Publish(dst.ctx))
			dst.check(high, high, false)
		})
	}
}

// The header ID excludes the seal. Serve a bad seal on the first fetch
// only, then allow the same ID to be retried with the genuine proof.
type badTipRouter struct {
	ExchangeRouter
	bad  core.ID
	body []byte
	sent bool
}

func (r *badTipRouter) Request(ctx context.Context, peer, route string, raw []byte) ([]byte, error) {
	var q query
	if err := wirecodec.Unmarshal(raw, &q); err != nil {
		return nil, err
	}
	if !r.sent && q.Block == r.bad {
		r.sent = true
		return r.body, nil
	}
	return r.ExchangeRouter.Request(ctx, peer, route, raw)
}

type retryLedger struct {
	CandidateLedger
	calls   int
	results chan error
}

func (l *retryLedger) VerifyCandidate(ctx context.Context, from chain.Point, blocks []core.Block) error {
	l.calls++
	var err error
	if l.calls == 2 {
		err = chain.ErrDependency
	} else {
		err = l.CandidateLedger.VerifyCandidate(ctx, from, blocks)
	}
	select {
	case l.results <- err:
	case <-ctx.Done():
		return ctx.Err()
	}
	return err
}

func TestReactorCandidateRetry(t *testing.T) {
	src, dst, high, _, head := candidatePeers(t, 65)
	b, err := src.ledger.Block(src.ctx, high)
	must(t, err)
	goodBody, err := src.protocols[0].EncodeBlock(b)
	must(t, err)
	e, err := composed.Unwrap(b)
	must(t, err)
	e.Proof[0] ^= 1
	bad, err := composed.Wrap(e)
	must(t, err)
	body, err := src.protocols[0].EncodeBlock(bad)
	must(t, err)
	dst.r.deps.Router = &badTipRouter{ExchangeRouter: dst.r.deps.Router, bad: bad.ID(), body: body}
	l := &retryLedger{CandidateLedger: dst.ledger, results: make(chan error, 3)}
	dst.r.deps.Ledger = l
	dst.r.candidates = l
	var ready atomic.Bool
	cancel, done := runCandidate(t, dst, ready.Store)
	for i := range 3 {
		select {
		case err := <-l.results:
			if !ready.Load() || (i == 0 && (err == nil || deliveryFailure(err))) || (i == 1 && !errors.Is(err, chain.ErrDependency)) || (i == 2 && err != nil) {
				t.Fatalf("attempt %d ready=%v result=%v", i, ready.Load(), err)
			}
		case err := <-done:
			t.Fatalf("runner exited before retry %d: %v", i, err)
		}
	}
	if dst.view().Best != high || !bytes.Equal(dst.r.batch.journal.candidateBlock(high), goodBody) || !ready.Load() {
		t.Fatal("invalid candidate retained or valid retry lost")
	}
	dst.check(head, dst.genesis, false)
	cancel()
	must(t, <-done)
	if ready.Load() {
		t.Fatal("readiness not withdrawn on stop")
	}
}
