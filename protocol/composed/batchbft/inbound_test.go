package batchbft

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/message"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/node"
)

func TestReactorInboundRead(t *testing.T) {
	for _, mode := range []string{"missing", "cancel", "block-miss-cancel", "ancestor-miss-cancel", "block", "ancestor", "mixed"} {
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
			case "block-miss-cancel":
				inj.key, inj.afterMiss, inj.fail = absent, true, context.Canceled
			case "ancestor-miss-cancel":
				inj.ns, inj.fail = "branchLinks", errors.Join(core.ErrNotFound, context.DeadlineExceeded)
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
			switch mode {
			case "missing", "cancel", "block-miss-cancel", "ancestor-miss-cancel":
				if mode == "missing" && !replication.OnlyMissing(rpcErr) || mode == "cancel" && !core.PureCancellation(rpcErr) {
					t.Fatal("unexpected RPC outcome", rpcErr)
				}
				if mode == "block-miss-cancel" || mode == "ancestor-miss-cancel" {
					var local *replication.LocalServiceError
					if inj.hits.Load() != 1 || !errors.Is(rpcErr, core.ErrNotFound) || !errors.Is(rpcErr, inj.fail) || errors.As(rpcErr, &local) {
						t.Fatal("lost or escalated canceled miss", rpcErr)
					}
				}
				must(t, request(known))
				if !ready.Load() {
					t.Fatal("stopped on benign request")
				}
				cancel()
				must(t, <-done)
			default:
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

func TestReactorInboundCanceledMissWithOutcome(t *testing.T) {
	for _, outcome := range []error{
		&replication.LocalServiceError{Cause: context.DeadlineExceeded},
		&core.CommittedError{Cause: context.Canceled},
		core.ErrCommitUnknown,
	} {
		r := &Reactor{}
		r.inbound, r.failInbound = context.WithCancelCause(t.Context())
		rpc := r.readFailure(errors.Join(core.ErrNotFound, context.Canceled, outcome))
		for _, err := range []error{rpc, context.Cause(r.inbound)} {
			if !errors.Is(err, outcome) || !errors.Is(err, core.ErrNotFound) || !errors.Is(err, context.Canceled) {
				t.Fatalf("lost %T in %v", outcome, err)
			}
		}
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

type startupRequest struct {
	request func()
	stopped bool
}

func (s *startupRequest) Start(context.Context) error { s.request(); return nil }
func (s *startupRequest) Stop(context.Context) error  { s.stopped = true; return nil }

func TestReactorInboundPreReady(t *testing.T) {
	for _, mode := range []string{"healthy", "failure", "failure-and-cancel"} {
		t.Run(mode, func(t *testing.T) {
			peers := map[string]*link{}
			client, server := member(t, peers, 0), member(t, peers, 14)
			server.link.peers = map[string]*link{}
			known := server.add(server.genesis, false)
			server.reopen()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			db := server.chainDB.db
			disk := errors.New("ledger failed before readiness")
			inj := &candidateDB{Database: db.Database, ns: "blocks", key: known, fail: disk}
			db.Database = inj
			defer func() { db.Database = inj.Database }()
			var rpc error
			next := &startupRequest{request: func() {
				inj.enabled.Store(mode != "healthy")
				_, rpc = client.r.request(client.ctx, server.name, query{Block: known})
				inj.enabled.Store(false)
				if mode == "failure-and-cancel" {
					cancel()
				}
			}}
			business := make(businessSignal)
			runner, err := node.NewRunner(node.RunnerConfig{}, node.RunnerDeps{
				Ledger: server.importer, Host: testHost{LedgerBound: server.ledger}, Consensus: business,
				Resources: []core.Lifecycle{server.r, next}, Workers: []node.Worker{server.r},
			})
			must(t, err)
			var states []bool
			err = runner.(interface {
				RunReady(context.Context, func(bool)) error
			}).RunReady(ctx, func(up bool) {
				states = append(states, up)
				if up {
					cancel()
				}
			})
			called := false
			select {
			case <-business:
				called = true
			default:
			}
			if !next.stopped {
				t.Fatal("later resource leaked")
			}
			if mode == "healthy" {
				must(t, rpc)
				must(t, err)
				if !called || len(states) != 2 || !states[0] || states[1] {
					t.Fatal("healthy startup", states, called)
				}
			} else {
				var local *replication.LocalServiceError
				if called || len(states) != 0 || !errors.Is(rpc, disk) || !errors.Is(err, disk) || !errors.As(err, &local) || strings.Count(err.Error(), disk.Error()) != 1 {
					t.Fatalf("called=%v states=%v rpc=%v result=%v", called, states, rpc, err)
				}
			}
			must(t, server.r.Start(server.ctx))
			server.check(known, server.genesis, false)
		})
	}
}

type startupRouter struct {
	ExchangeRouter
	registered func()
}

func (r startupRouter) Register(name string, h message.Handler) (message.Registration, error) {
	reg, err := r.ExchangeRouter.Register(name, h)
	if err == nil {
		r.registered()
	}
	return reg, err
}

func TestReactorInboundCancelDrain(t *testing.T) {
	peers := map[string]*link{}
	client, server := member(t, peers, 0), member(t, peers, 14)
	server.link.peers = map[string]*link{}
	server.reopen()
	read := drainingLedger{server.ledger, client.add(client.genesis, false), make(chan struct{}), errors.New("cleanup failed")}
	server.r.deps.Ledger = read
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rpc := make(chan error, 1)
	server.r.deps.Router = startupRouter{server.r.deps.Router, func() {
		go func() {
			_, err := client.r.request(client.ctx, server.name, query{Block: read.target})
			rpc <- err
		}()
		select {
		case <-read.started:
		case <-ctx.Done():
		}
	}}
	done := make(chan error, 1)
	go func() { done <- server.r.Start(ctx) }()
	// Wait for the startup writer to queue behind the in-flight read.
	deadline := time.After(3 * time.Second)
	for server.r.reads.TryRLock() {
		server.r.reads.RUnlock()
		select {
		case err := <-done:
			t.Fatal("unexpected startup exit", err)
		case <-deadline:
			t.Fatal("startup did not reach read barrier")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !errors.Is(err, read.fault) || !errors.Is(<-rpc, read.fault) {
			t.Fatal("lost cleanup failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("startup did not cancel request")
	}
}
