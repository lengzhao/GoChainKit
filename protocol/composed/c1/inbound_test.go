package c1

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
)

func TestReactorInboundRead(t *testing.T) {
	for _, mode := range []string{"missing", "cancel", "block", "ancestor", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			peers := map[string]*link{}
			client, server := member(t, peers, 0), member(t, peers, 14)
			server.link.peers = map[string]*link{} // only inbound traffic
			known := server.add(server.genesis, false)
			absent := client.add(client.genesis, true)
			server.reopen()
			db := server.chainDB.db
			disk := errors.New("inbound ledger read failed")
			inj := &candidateDB{Database: db.Database, ns: "blocks", key: known, fail: disk}
			switch mode {
			case "missing", "mixed":
				inj.key, inj.afterMiss = absent, true
				inj.fail = &replication.LocalServiceError{Cause: disk}
			case "cancel":
				inj.fail = errors.Join(context.Canceled, context.DeadlineExceeded)
			case "ancestor":
				inj.ns = "branchLinks"
				inj.fail = errors.Join(core.ErrNotFound, context.Canceled, disk)
			}
			db.Database = inj
			var ready atomic.Bool
			up := make(chan struct{})
			cancel, done := runCandidate(t, server, func(v bool) {
				ready.Store(v)
				if v {
					close(up)
				}
			})
			select {
			case <-up:
			case err := <-done:
				t.Fatal("startup", err)
			}
			request := func(id core.ID) error {
				_, err := client.r.request(client.ctx, server.name, query{Block: id})
				return err
			}
			reject(t, request("short"))
			must(t, request(known))
			inj.enabled.Store(mode != "missing")
			rpcErr := request(inj.key)
			inj.enabled.Store(false)
			if mode == "missing" || mode == "cancel" {
				if mode == "missing" && !replication.OnlyMissing(rpcErr) || mode == "cancel" && !core.PureCancellation(rpcErr) {
					t.Fatal("unexpected RPC outcome", rpcErr)
				}
				must(t, request(known))
				if !ready.Load() {
					t.Fatal("stopped on benign request")
				}
				cancel()
				must(t, <-done)
			} else {
				reject(t, rpcErr)
				err := <-done
				var local *replication.LocalServiceError
				if inj.hits.Load() != 1 || ready.Load() || !errors.As(err, &local) || !errors.Is(err, inj.fail) || !errors.Is(err, disk) || mode == "mixed" && !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("reads=%d ready=%v runner=%v", inj.hits.Load(), ready.Load(), err)
				}
			}
			db.Database = inj.Database
			server.check(known, server.genesis, false)
		})
	}
}

func TestReactorInboundRecovery(t *testing.T) {
	peers := map[string]*link{}
	source, server := member(t, peers, 0), member(t, peers, 14)
	first := source.add(source.genesis, false)
	target := source.extend(first, 22, true)
	must(t, server.r.receive(server.ctx, page{Decision: server.proof(t, Position{0, Precommit}, target)}))
	server.reopen()
	source.hideBlocks.Store(true)
	db := server.chainDB.db
	disk := errors.New("read during recovery")
	inj := &candidateDB{Database: db.Database, ns: "blocks", key: first, afterMiss: true, fail: disk}
	db.Database = inj
	var everReady atomic.Bool
	_, done := runCandidate(t, server, func(up bool) {
		if up {
			everReady.Store(true)
		}
	})
	select {
	case <-source.missing:
	case err := <-done:
		t.Fatal("early exit", err)
	}
	inj.enabled.Store(true)
	_, err := source.r.request(source.ctx, server.name, query{Block: first})
	reject(t, err)
	err = <-done // the peer is still unavailable; a fault must wake Start
	db.Database = inj.Database
	var local *replication.LocalServiceError
	if inj.hits.Load() != 1 || everReady.Load() || !errors.As(err, &local) || !errors.Is(err, disk) || !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("reads=%d ready=%v start=%v", inj.hits.Load(), everReady.Load(), err)
	}
	server.check(server.genesis, server.genesis, false)
	// Reuse the very same recovery configuration, journal and reactor.
	source.hideBlocks.Store(false)
	must(t, server.r.Start(server.ctx))
	server.check(target, target, false)
	must(t, server.ledger.VerifyAll(server.ctx))
}

func TestReactorInboundBeforeRun(t *testing.T) {
	peers := map[string]*link{}
	holder, server, client := member(t, peers, 0), member(t, peers, 14), member(t, peers, 2)
	target := holder.extend(holder.genesis, 23, true)
	must(t, client.r.receive(client.ctx, page{Decision: client.proof(t, Position{0, Precommit}, target)}))
	db := server.chainDB.db
	disk := errors.New("read after route registration")
	inj := &candidateDB{Database: db.Database, ns: "blocks", key: target, afterMiss: true, fail: disk}
	db.Database = inj
	inj.enabled.Store(true)
	client.pull(server)
	db.Database = inj.Database
	ctx, cancel := context.WithTimeout(server.ctx, 3*time.Second)
	defer cancel()
	if err := server.r.Run(ctx); !errors.Is(err, disk) || inj.hits.Load() != 1 {
		t.Fatalf("lost pre-Run fault: %v", err)
	}
	if client.r.batch.journal.hasHistory(target) {
		t.Fatal("unexpected history")
	}
	client.pull(holder)
	client.step(time.Now())
	client.check(target, target, false)
}

type drainingLedger struct {
	CandidateLedger
	target  core.ID
	started chan struct{}
	fault   error
}

func (l drainingLedger) Block(ctx context.Context, id core.ID) (core.Block, error) {
	if id != l.target {
		return l.CandidateLedger.Block(ctx, id)
	}
	close(l.started)
	<-ctx.Done() // registration.Close cancels this in-flight handler
	return nil, errors.Join(ctx.Err(), l.fault)
}

func TestReactorInboundShutdown(t *testing.T) {
	peers := map[string]*link{}
	client, server := member(t, peers, 0), member(t, peers, 14)
	server.link.peers = map[string]*link{}
	target := server.extend(server.genesis, 23, true)
	must(t, server.r.receive(server.ctx, page{Decision: server.proof(t, Position{0, Precommit}, target)}))
	must(t, server.r.batch.Publish(server.ctx))
	server.check(target, target, false)
	server.reopen()
	fault := drainingLedger{server.ledger, client.add(client.genesis, false), make(chan struct{}), errors.New("late read cleanup")}
	server.r.deps.Ledger = fault
	up := make(chan struct{})
	cancel, done := runCandidate(t, server, func(v bool) {
		if v {
			close(up)
		}
	})
	select {
	case <-up:
	case err := <-done:
		t.Fatal("startup", err)
	}
	request := make(chan error, 1)
	go func() {
		_, err := client.r.request(client.ctx, server.name, query{Block: fault.target})
		request <- err
	}()
	select {
	case <-fault.started:
	case err := <-request:
		t.Fatal("missed read", err)
	case <-done:
		t.Fatal("early runner exit")
	}
	cancel()
	select {
	case err := <-done:
		var local *replication.LocalServiceError
		if !errors.Is(err, context.Canceled) || !errors.Is(err, fault.fault) || !errors.As(err, &local) {
			t.Fatal("shutdown lost read fault", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("handler not drained")
	}
	reject(t, <-request)
	server.check(target, target, false)
	server.r.deps.Ledger = server.ledger
	must(t, server.r.Start(server.ctx))
	server.check(target, target, false)
}
