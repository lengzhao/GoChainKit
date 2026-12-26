package batchbft

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/message"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
)

type ExchangeRouter interface {
	core.ProtocolBound
	message.Registrar
	message.Requester
}

type BlockInstaller interface {
	replication.BlockImporter
	replication.CandidateBudget
	Installer
}

type exchangeDeps struct {
	Ledger   CandidateLedger
	Importer BlockInstaller
	Peers    networkcap.PeerView
	Router   ExchangeRouter
}

// Reactor serves one fixed checkpoint. Start blocks business startup until
// local recovery completes. Run returns after publication.
type Reactor struct {
	complete                         bool
	started                          time.Time
	last                             Position
	decided                          time.Time
	deps                             exchangeDeps
	poll, timeoutpoll, timeout, skew time.Duration
	batch                            *Batch

	reg message.Registration
	// One failure signal per registration. It spans recovery and Run and
	// cannot be overwritten by cancellation of either caller.
	inbound     context.Context
	failInbound context.CancelCauseFunc
	reads       sync.RWMutex // finish recovery-time reads before reporting startup success
	mu          sync.Mutex   // serialize inbound vote application with timer decisions
	wait        Position
	deadline    time.Time
}

func newReactor(d HostDeps) *Reactor {
	return &Reactor{deps: exchangeDeps{Ledger: d.Ledger, Importer: d.Importer, Peers: d.Peers, Router: d.Router}, poll: 200 * time.Millisecond, timeout: time.Second}
}

func (r *Reactor) Start(ctx context.Context) (err error) {
	if r.batch == nil || r.inbound != nil {
		return core.ErrClosed
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, r.closeRoute())
		}
	}()
	r.inbound, r.failInbound = context.WithCancelCause(context.Background())
	ctx, cancel := r.watchInbound(ctx)
	defer cancel()
	r.reg, err = r.deps.Router.Register(route, r.serve)
	if err != nil {
		return err
	}
	if err = r.recover(ctx); err != nil {
		return err
	}
	// In-flight reads use the request context. Unregister on cancellation
	// so a reader waiting for that context can release the startup barrier.
	closed := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { closed <- r.closeRoute() })
	r.reads.Lock()
	r.reads.Unlock()
	// Release the barrier before joining Close: new handlers may be queued.
	if !stop() {
		return errors.Join(ctx.Err(), <-closed)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.PreReady()
}

// PreReady checks for a fault after subsequent resources have started.
// On failure, drain the route here so Stop only has the journal left to close.
func (r *Reactor) PreReady() error {
	if r.reg == nil {
		return core.ErrClosed
	}
	if r.inbound.Err() != nil {
		return r.closeRoute()
	}
	return nil
}

func (r *Reactor) recover(ctx context.Context) error {
	st, err := r.batch.Status()
	if err != nil {
		return err
	}
	if st.Decision.Value == "" {
		return r.batch.Refresh(ctx)
	}
	ticker := time.NewTicker(r.poll)
	defer ticker.Stop()
	for {
		if err := r.inbound.Err(); err != nil {
			return err
		}
		done, err := r.publish(ctx)
		r.complete = done
		if err != nil || done {
			return err
		}
		for _, peer := range r.deps.Peers.Peers() {
			if err := r.fetch(ctx, peer, st.Decision.Value, true); err != nil {
				return err
			}
			if r.batch.journal.hasHistory(st.Decision.Value) {
				break
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Cancel the active phase, including blocking outbound requests, on a
// local serving fault. The registration retains the cause across phases.
func (r *Reactor) watchInbound(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(r.inbound, cancel)
	return ctx, func() { stop(); cancel() }
}

// Close waits for handlers. Collect the first failure afterwards so a read
// failing concurrently with shutdown cannot be mistaken for cancellation.
func (r *Reactor) closeRoute() error {
	if r.reg == nil {
		return nil
	}
	err := r.reg.Close()
	r.reg = nil
	return errors.Join(err, context.Cause(r.inbound))
}

func (r *Reactor) Stop(context.Context) error {
	return r.closeRoute()
}

// Installed marks a journal entry, not a completed ledger/pool transition.
func (r *Reactor) publish(ctx context.Context) (bool, error) {
	st, err := r.batch.Status()
	if err != nil || st.Decision.Value == "" {
		return false, err
	}
	d, pending, err := r.deps.Ledger.Finality(ctx)
	if err != nil {
		return false, err
	}
	if st.Installed && !pending && r.batch.Checkpoint().matchesDecision(d, st.Decision.Value) {
		return true, nil
	}
	if !r.batch.journal.hasHistory(st.Decision.Value) {
		if _, err = r.deps.Ledger.Block(ctx, st.Decision.Value); replication.OnlyMissing(err) {
			return false, nil
		}
		if err != nil {
			return false, localFailure(err)
		}
	}
	if err = r.batch.Publish(ctx); err != nil {
		return false, err
	}
	d, pending, err = r.deps.Ledger.Finality(ctx)
	if err != nil {
		return false, err
	}
	if pending || !r.batch.Checkpoint().matchesDecision(d, st.Decision.Value) {
		return false, core.ErrConflict
	}
	return true, nil
}

// Peer I/O never owns the round timer. The router bounds individual RPCs.
func (r *Reactor) Run(ctx context.Context) (err error) {
	if r.reg == nil {
		return core.ErrClosed
	}
	defer func() { err = errors.Join(err, r.closeRoute()) }()
	if r.inbound.Err() != nil {
		return nil // closeRoute reports the failure between Start and Run
	}
	ctx, cancel := r.watchInbound(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.exchange(ctx) }()
	ticker := time.NewTicker(r.poll)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case now := <-ticker.C:
			if err := r.tick(ctx, now); err != nil || r.complete {
				cancel()
				workerErr := <-done
				if r.complete && replication.OnlyExpected(workerErr, func(e error) bool { return e == context.Canceled }) {
					workerErr = nil
				}
				return errors.Join(err, workerErr)
			}
		}
	}
}

func (r *Reactor) exchange(ctx context.Context) error {
	offsets := map[string]uint64{}
	ticker := time.NewTicker(r.poll)
	defer ticker.Stop()
	for {
		next := map[string]uint64{}
		for _, peer := range r.deps.Peers.Peers() {
			offset, err := r.syncPeer(ctx, peer, offsets[peer])
			if err != nil {
				return err
			}
			next[peer] = offset
		}
		offsets = next
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *Reactor) elapsed(now time.Time, pos Position) bool {
	if r.wait != pos {
		r.wait = pos
		// Linear backoff, saturating before duration overflow.
		n := min(pos.Round, uint64(math.MaxInt64/r.timeout)-1) + 1
		r.deadline = now.Add(time.Duration(n) * r.timeout)
	}
	return !now.Before(r.deadline)
}

func (r *Reactor) tick(ctx context.Context, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.batch
	st, err := b.Status()
	if err != nil {
		return err
	}
	if st.Decision.Value != "" {
		r.complete, err = r.publish(ctx)
		return err
	}
	if err = b.Refresh(ctx); err != nil {
		return err
	}
	if b.deps.Observer || now.Before(b.start) {
		return nil
	}
	j := b.journal
	j.mu.Lock()
	s := &j.state
	st = s.Status
	round := st.Floor.Round
	p, c := s.rows[Position{round, Prevote}], s.rows[Position{round, Precommit}]
	hasP, hasC := p != nil && p.participants >= Quorum, c != nil && c.participants >= Quorum
	_, readyP := s.histories[st.Proposal]
	readyC := s.precommit(round) != "" || p.proof("") != nil
	j.mu.Unlock()
	pos := st.Floor
	switch {
	case st.Pending.Phase != 0:
		pos = st.Pending.Position
	case pos.Phase <= Prevote:
		if pos.Phase == Proposal && j.member == j.committee.Proposer(round) && st.Proposal == "" {
			_, err = b.Sign(ctx, pos)
			if !replication.OnlyMissing(err) {
				return err
			}
		}
		if !readyP && !r.elapsed(now, Position{round, Proposal}) {
			return nil
		}
		pos.Phase = Prevote
	case pos.Phase == Precommit:
		if !hasP || !readyC && !r.elapsed(now, pos) {
			return nil
		}
	case pos.Phase == Closed:
		if hasC && r.elapsed(now, pos) {
			return b.Expire(ctx, round)
		}
		return nil
	}
	_, err = b.Sign(ctx, pos)
	return err
}
