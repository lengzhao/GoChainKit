package batchbft

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
)

func TestRunnerMixedBlockLookup(t *testing.T) {
	for _, phase := range []string{"fetch", "publish"} {
		t.Run(phase, func(t *testing.T) {
			src, dst, high, low, head := candidatePeers(t, 65)
			disk := errors.New("view cleanup failed")
			var cause error = disk
			if phase == "publish" {
				// Isolate the timer's certified body lookup from peer fetches.
				delete(dst.peers, src.name)
				cause = &replication.LocalServiceError{Cause: disk}
			}
			db := dst.chainDB.db
			inj := &candidateDB{Database: db.Database, ns: "blocks", key: high, afterMiss: true, fail: cause}
			db.Database = inj
			var ready atomic.Bool
			started := make(chan struct{})
			_, done := runCandidate(t, dst, func(up bool) {
				ready.Store(up)
				if up {
					inj.enabled.Store(true)
					close(started)
				}
			})
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("startup failed: %v", err)
			}
			if phase == "publish" {
				must(t, dst.r.receive(dst.ctx, page{Decision: dst.proof(t, Position{0, Precommit}, high)}))
			}
			err := <-done
			db.Database = inj.Database
			var local *replication.LocalServiceError
			if !errors.As(err, &local) || !errors.Is(err, cause) || !errors.Is(err, disk) || !errors.Is(err, core.ErrNotFound) || ready.Load() || inj.hits.Load() != 1 {
				t.Fatalf("reads=%d ready=%v err=%v", inj.hits.Load(), ready.Load(), err)
			}
			if dst.view().Best != low || dst.r.batch.journal.hasHistory(high) {
				t.Fatal("promoted candidate after failed read")
			}
			dst.check(head, dst.genesis, false)
			dst.peers[src.name] = src.link
			dst.reopen()
			must(t, dst.r.Start(dst.ctx))
			if phase == "fetch" {
				dst.pull(src)
				if dst.view().Best != high {
					t.Fatal("healthy retry failed")
				}
				dst.check(head, dst.genesis, false)
			} else {
				dst.check(high, high, false)
			}
		})
	}
}

func TestRestoreMixedBlockLookup(t *testing.T) {
	src, dst, high, _, head := candidatePeers(t, 65)
	must(t, dst.r.Start(dst.ctx))
	dst.pull(src)
	must(t, dst.r.batch.Accept(dst.ctx, dst.proof(t, Position{0, Precommit}, high)))
	db := dst.chainDB.db
	disk := errors.New("restore lookup failed")
	for _, cause := range []error{disk, &replication.LocalServiceError{Cause: disk}} {
		inj := &candidateDB{Database: db.Database, ns: "blocks", key: high, afterMiss: true, fail: cause}
		inj.enabled.Store(true)
		db.Database = inj
		err := dst.r.batch.Publish(dst.ctx)
		db.Database = inj.Database
		var local *replication.LocalServiceError
		if inj.hits.Load() != 1 || !errors.Is(err, cause) || !errors.Is(err, core.ErrNotFound) || !errors.As(err, &local) {
			t.Fatalf("reads=%d err=%v", inj.hits.Load(), err)
		}
		dst.check(head, dst.genesis, false)
	}
	dst.reopen()
	must(t, dst.r.Start(dst.ctx))
	dst.check(high, high, false)
	must(t, dst.ledger.VerifyAll(dst.ctx))
}

type ancestorFault struct {
	CandidateLedger
	err error
}

func (l ancestorFault) AncestorAt(context.Context, core.ID, uint64) (core.ID, error) {
	return "", l.err
}

func TestFetchAncestorLookup(t *testing.T) {
	src, dst, high, low, head := candidatePeers(t, 65)
	must(t, dst.r.Start(dst.ctx))
	disk := errors.New("ancestor index read failed")
	missing := fmt.Errorf("index: %w", errors.Join(core.ErrNotFound, fmt.Errorf("link: %w", core.ErrNotFound)))
	for _, tc := range []struct {
		err, want error
		local     bool
	}{
		{missing, nil, false},
		{errors.Join(context.Canceled, context.DeadlineExceeded), context.Canceled, false},
		{errors.Join(missing, context.Canceled, disk), disk, true},
		{&replication.LocalServiceError{Cause: missing}, core.ErrNotFound, true},
	} {
		dst.r.deps.Ledger = ancestorFault{dst.ledger, tc.err}
		err := dst.r.fetch(dst.ctx, src.name, high, false)
		var local *replication.LocalServiceError
		if !errors.Is(err, tc.want) || errors.As(err, &local) != tc.local {
			t.Fatalf("ancestor failure %v yielded %v", tc.err, err)
		}
		if dst.view().Best != low {
			t.Fatal("unexpected promotion")
		}
		dst.check(head, dst.genesis, false)
	}
	dst.r.deps.Ledger = dst.ledger
	dst.pull(src)
	if dst.view().Best != high {
		t.Fatal("healthy retry failed")
	}
}

func TestDeliveryErrorClassification(t *testing.T) {
	disk := errors.New("read failure")
	duplicate := fmt.Errorf("import: %w", errors.Join(core.ErrAlreadyCommitted, core.ErrAlreadyCommitted))
	if !onlyDuplicate(duplicate) || onlyDuplicate(errors.Join(duplicate, disk)) {
		t.Fatal("expected only pure duplicates to be skipped")
	}
	side := &chain.SideBranchError{Reason: chain.SideForkDepth}
	if !onlySideRefusal(side, chain.SideForkDepth) || onlySideRefusal(errors.Join(side, &chain.SideBranchError{Reason: chain.SideLimit}), chain.SideForkDepth) {
		t.Fatal("expected only pure depth refusals to allow staging")
	}
	for _, signal := range []error{core.ErrNotFound, duplicate, side, chain.ErrDependency} {
		err := importFailure(errors.Join(signal, disk))
		var local *replication.LocalServiceError
		if !errors.As(err, &local) || !errors.Is(err, disk) || !errors.Is(err, signal) {
			t.Fatalf("mixed import error lost: %v", err)
		}
	}
	for _, rejection := range []error{core.ErrNotFound, chain.ErrDependency, side, &core.TransactionError{Disposition: core.TransactionRejected, Cause: core.ErrNotFound}} {
		must(t, importFailure(rejection))
	}
}
