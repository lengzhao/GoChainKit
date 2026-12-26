package batchbft

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/storage"

	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/network/router"
	"github.com/lengzhao/GoChainKit/node"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

// Only the transport is simulated. Each member has its own router, Bolt
// chain, pool, signer, journal and branch importer.
type link struct {
	core.ProtocolBound
	name                string
	peers               map[string]*link
	handler             networkcap.Handler
	offline, hideBlocks atomic.Bool
	missing             chan struct{}
}

func (l *link) Peers() []string {
	var out []string
	for k := range l.peers {
		if k != l.name {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}
func (l *link) Handle(h networkcap.Handler) error { l.handler = h; return nil }
func (l *link) Request(ctx context.Context, peer string, raw []byte) ([]byte, error) {
	other := l.peers[peer]
	if other == nil || l.offline.Load() || other.offline.Load() {
		return nil, core.ErrClosed
	}
	if other.hideBlocks.Load() {
		var q query
		if err := wirecodec.Unmarshal(raw[2+len(route):], &q); err != nil {
			return nil, err
		}
		if q.Block != "" {
			select {
			case other.missing <- struct{}{}:
			default:
			}
			return nil, core.ErrNotFound
		}
	}
	return other.handler(ctx, l.name, raw)
}

type participant struct {
	*network
	*link
	r *singleBatch
}

func member(t *testing.T, peers map[string]*link, i int) *participant {
	n := newNetwork(t)
	l := &link{ProtocolBound: n.protocols[0], peers: peers, name: fmt.Sprint(i), missing: make(chan struct{}, 1)}
	peers[l.name] = l
	rt, err := router.New(router.Config{}, router.Deps{Network: l})
	must(t, err)
	must(t, rt.Start(n.ctx))
	t.Cleanup(func() { must(t, rt.Stop(context.Background())) })
	db, err := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "relay.db")})
	must(t, err)
	d := HostDeps{Protocol: n.protocols[0], Ledger: n.ledger, Importer: n.importer.(BlockInstaller), Signer: n.keys[i], Journal: db, Router: rt, Peers: l}
	r, err := testBatch(d, "", 10*time.Millisecond)
	must(t, err)
	must(t, r.Start(n.ctx))
	m := &participant{n, l, r}
	t.Cleanup(func() { must(t, m.r.Stop(context.Background())) })
	return m
}
func (m *participant) reopen() {
	must(m.t, m.r.Stop(m.ctx))
	r, err := testBatch(m.r.host, m.genesis, 10*time.Millisecond)
	must(m.t, err)
	m.r = r
}
func (m *participant) pull(other *participant) {
	m.t.Helper()
	var offset uint64
	for {
		var err error
		offset, err = m.r.syncPeer(m.ctx, other.name, offset)
		must(m.t, err)
		if offset == 0 {
			return
		}
	}
}
func (m *participant) step(now time.Time) { m.t.Helper(); must(m.t, m.r.tick(m.ctx, now)) }
func (m *participant) view() Status       { return status(m.t, m.r.batch.journal) }

func TestReactorSilentSix(t *testing.T) {
	for _, height := range []uint64{25, 65} {
		t.Run(fmt.Sprint(height), func(t *testing.T) { silentSix(t, height) })
	}
}

func silentSix(t *testing.T, height uint64) {
	peers := map[string]*link{}
	var active []*participant
	for i := range Quorum {
		active = append(active, member(t, peers, i))
	}
	first, holder := active[0], active[14]
	// E wins on suffix. The only holder creates the higher branch
	// before the common head advances beyond the admission window.
	var low, high core.ID
	if height == 25 {
		parent := holder.extend(holder.genesis, 22, false)
		low = holder.add(parent, true)
		high = holder.add(parent, false)
	} else {
		high = holder.extend(holder.add(holder.genesis, false), 22, true)
		low = holder.extend(holder.genesis, 23, true)
	}
	head := holder.extend(low, int(height)-23, false)
	for h := uint64(1); h <= height; h++ {
		id, err := holder.ledger.AncestorAt(holder.ctx, head, h)
		must(t, err)
		b, err := holder.ledger.Block(holder.ctx, id)
		must(t, err)
		for _, m := range active[:14] {
			must(t, m.importer.Import(m.ctx, b, nil))
		}
	}
	must(t, holder.r.batch.Refresh(holder.ctx))
	holder.check(head, holder.genesis, false)
	holder.reopen()
	must(t, holder.r.Start(holder.ctx))
	if holder.view().Best != high {
		t.Fatal("lost side history on restart")
	}
	holder.hideBlocks.Store(true)
	now := time.Now()
	step := func() {
		for _, m := range active {
			m.step(now)
		}
		now = now.Add(3 * time.Second)
	}
	fan := func() {
		for _, m := range active[1:] {
			first.pull(m)
		}
		for _, m := range active[1:] {
			m.pull(first)
		}
	}
	first.step(now)
	fan()
	step() // 14 P(low), one P(nil)
	fan()
	for _, m := range active {
		if len(m.r.batch.Proof(Position{0, Prevote}, low)) != 0 || len(m.r.batch.Votes(Position{0, Prevote})) != 15 {
			t.Fatal("expected mixed participation")
		}
	}
	step()
	step() // C(nil)
	fan()
	step()
	step() // expire, with no business block
	for i, m := range active {
		s := m.view()
		if s.Floor != (Position{1, Proposal}) || s.Decision.Value != "" || i != 14 && s.Best != low {
			t.Fatalf("member %d advanced incorrectly: %+v", i, s)
		}
		m.check(head, m.genesis, false)
	}
	holder.hideBlocks.Store(false)
	first.pull(holder)
	first.reopen()
	must(t, first.r.Start(first.ctx))
	// A restarted receiver must relay the history even if the original
	// holder stops serving blocks before round 1.
	holder.hideBlocks.Store(true)
	fan()
	for _, m := range active {
		if m.view().Best != high {
			t.Fatal("best not relayed")
		}
		m.check(head, m.genesis, false)
	}
	active[1].step(now)
	fan()
	step() // all P(high)
	fan()
	step() // all C(high)
	fan()
	step()
	for _, m := range active {
		if m.view().Decision != (Evidence{1, high}) {
			t.Fatal("wrong decision")
		}
		m.check(high, high, false)
	}
}

type testHost struct {
	core.ConsensusHost
	core.LedgerBound
}

type businessSignal chan struct{}

func (b businessSignal) Run(ctx context.Context, _ core.ConsensusHost) error {
	close(b)
	<-ctx.Done()
	return ctx.Err()
}

func TestReactorRecovery(t *testing.T) {
	peers := map[string]*link{}
	source, dst := member(t, peers, 0), member(t, peers, 1)
	ctx := dst.ctx
	target := source.extend(source.genesis, 23, false)
	must(t, source.r.batch.Refresh(ctx))
	// Receive an old decision out of order after enough mixed material to
	// cross a page. The destination sees the certificate before the blocks.
	for round := uint64(1); round <= 5; round++ {
		must(t, source.r.batch.Accept(ctx, source.proof(t, Position{round, Prevote}, "")))
	}
	must(t, source.r.batch.Accept(ctx, source.proof(t, Position{0, Precommit}, target)))
	dst.offline.Store(true)
	dst.pull(source)
	if dst.view().Decision.Value != "" {
		t.Fatal("partition leaked")
	}
	dst.offline.Store(false)
	source.hideBlocks.Store(true)
	dst.pull(source)
	dst.pull(source)
	if dst.view().Decision != (Evidence{0, target}) || dst.view().Installed || len(dst.r.batch.Votes(Position{5, Prevote})) != Quorum {
		t.Fatal("missing decision, pagination or premature installation")
	}
	dst.check(dst.genesis, dst.genesis, false)
	dst.reopen()
	select {
	case <-source.missing:
	default:
	}
	// Cancel a recovery attempt with missing data and reopen the same DB.
	attempt, cancel := context.WithCancel(ctx)
	result := make(chan error, 1)
	go func() { result <- dst.r.Start(attempt) }()
	select {
	case <-source.missing:
	case err := <-result:
		t.Fatal("early ready", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no recovery request")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	dst.reopen()
	select {
	case <-source.missing:
	default:
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	business := businessSignal(make(chan struct{}))
	runner, err := node.NewRunner(node.RunnerConfig{}, node.RunnerDeps{
		Ledger: dst.importer, Host: testHost{LedgerBound: dst.ledger}, Consensus: business,
		Resources: []core.Lifecycle{dst.r}, Workers: []node.Worker{dst.r},
	})
	must(t, err)
	ready := make(chan bool, 2)
	go func() {
		result <- runner.(interface {
			RunReady(context.Context, func(bool)) error
		}).RunReady(run, func(v bool) { ready <- v })
	}()
	select {
	case <-source.missing:
	case err := <-result:
		t.Fatal("early ready", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no retry")
	}
	// Recovery-only route is already serving the decision. No signing.
	source.pull(dst)
	if len(dst.r.batch.Signed()) != 0 {
		t.Fatal("signed in recovery")
	}
	dst.check(dst.genesis, dst.genesis, false)
	select {
	case <-business:
		t.Fatal("business started before recovery")
	case <-ready:
		t.Fatal("runner reported ready before recovery")
	default:
	}
	source.hideBlocks.Store(false)
	select {
	case up := <-ready:
		if !up {
			t.Fatal("unexpected shutdown")
		}
	case err := <-result:
		t.Fatal("runner stopped", err)
	case <-time.After(15 * time.Second):
		t.Fatal("stuck recovery")
	}
	dst.check(target, target, false)
	select {
	case <-business:
	case <-time.After(5 * time.Second):
		t.Fatal("business never started")
	}
	stop()
	must(t, <-result)
	if <-ready {
		t.Fatal("readiness not withdrawn")
	}
	if !dst.view().Installed || len(dst.r.batch.Signed()) != 0 {
		t.Fatal("incomplete recovery")
	}
	dst.reopen()
	must(t, dst.r.Start(ctx))
	dst.check(target, target, false)
}

func TestReactorRun(t *testing.T) {
	peers := map[string]*link{}
	source, dst := member(t, peers, 0), member(t, peers, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// This worker has no business blocks. It must still sign nil and
	// progress with a quorum of mixed votes, then catch an old decision.
	dst.r.timeout = 20 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- dst.r.Run(ctx) }()
	wait := func(f func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !f() {
			select {
			case err := <-done:
				t.Fatal("worker exited", err)
			case <-time.After(10 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatal("worker stalled")
			}
		}
	}
	wait(func() bool { return len(dst.r.batch.Signed()) == 1 })
	if v := dst.r.batch.Signed()[0]; v.Value != "" || v.Phase != Prevote {
		t.Fatal("expected nil prevote")
	}
	target := source.extend(source.genesis, 23, true)
	source.hideBlocks.Store(true)
	for _, phase := range []Phase{Prevote, Precommit} {
		for i := uint8(2); i <= 15; i++ {
			value := core.ID("")
			if i >= 8 {
				value = target
			}
			must(t, source.r.batch.Receive(ctx, source.vote(t, i, Position{0, phase}, value)))
		}
		if phase == Prevote {
			wait(func() bool { return len(dst.r.batch.Signed()) == 2 })
		}
	}
	wait(func() bool { return dst.view().Floor.Round >= 1 })
	dst.check(dst.genesis, dst.genesis, false)
	// The original C(nil) for some identities must not mask a later certificate.
	cert := Proof{}
	for i := uint8(2); i <= 16; i++ {
		cert = append(cert, source.vote(t, i, Position{0, Precommit}, target))
	}
	must(t, source.r.batch.Accept(ctx, cert))
	wait(func() bool { return dst.view().Decision.Value == target })
	if dst.view().Installed || dst.view().Floor.Round < 1 {
		t.Fatal("missing block or watermark check")
	}
	source.hideBlocks.Store(false)
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("reactor did not exit after publication")
	}
	dst.check(target, target, false)
}

func TestReactorRejectsInvalidEvidence(t *testing.T) {
	peers := map[string]*link{}
	a, b := member(t, peers, 0), member(t, peers, 1)
	ctx := a.ctx
	q, err := wirecodec.Marshal(query{})
	must(t, err)
	_, err = b.r.deps.Router.Request(ctx, a.name, route, q)
	reject(t, err)
	p := a.proof(t, Position{8, Precommit}, a.genesis)
	p[0].Signature = "wrong"
	bad := p[1]
	bad.Member = Members
	must(t, b.r.receive(ctx, page{Decision: p, Votes: []Vote{bad, p[0]}}))
	if b.view().Decision.Value != "" || len(b.r.batch.Votes(p[0].Position)) != 0 {
		t.Fatal("accepted forged evidence")
	}
	// An absent journal must not silently bootstrap even when F is known.

	d := a.r.host
	must(t, a.r.Stop(ctx))
	d.Journal = backend.NewMemory()
	r, err := testBatch(d, a.genesis, 0)
	must(t, err)
	if err = r.Start(ctx); err == nil || r.reg != nil || r.db != nil {
		t.Fatal("opened missing journal", err)
	}
	d = a.r.host
	d.Importer = b.r.deps.Importer
	_, err = testBatch(d, a.genesis, 0)
	if !errors.Is(err, core.ErrLedgerMismatch) {
		t.Fatal("accepted foreign importer")
	}
}

func TestReactorPendingRestart(t *testing.T) {
	m := member(t, map[string]*link{}, 0)
	ctx := m.ctx
	parent := m.extend(m.genesis, 22, true)
	tx := m.tx(0)
	m.add(parent, false, tx)
	target := m.add(parent, true)
	must(t, m.r.batch.Accept(ctx, m.proof(t, Position{0, Precommit}, target)))
	m.chainDB.db.at, m.chainDB.db.committed = 1, true
	if err := m.r.tick(ctx, time.Now()); !errors.Is(err, core.ErrCommitUnknown) {
		t.Fatal(err)
	}
	m.check(target, target, true)
	if !m.view().Installed {
		t.Fatal("expected local install marker")
	}
	m.reopen()
	must(t, m.r.Start(ctx))
	m.check(target, target, false)
	pool, err := m.pool.Candidates(ctx)
	must(t, err)
	if len(pool) != 1 || pool[0].ID() != tx.ID() {
		t.Fatal("ready before pool replay")
	}
}

// singleBatch owns a disposable journal for tests that inspect one checkpoint.
type singleBatch struct {
	*Reactor
	host   HostDeps
	anchor core.ID
	db     storage.Database
}

func testBatch(d HostDeps, anchor core.ID, poll time.Duration) (*singleBatch, error) {
	if _, err := d.bind(); err != nil {
		return nil, err
	}
	r := newReactor(d)
	if poll != 0 {
		r.poll = poll
	}
	return &singleBatch{Reactor: r, host: d, anchor: anchor}, nil
}
func (r *singleBatch) Start(ctx context.Context) (err error) {
	if r.db != nil {
		return core.ErrClosed
	}
	if r.inbound != nil {
		next := newReactor(r.host)
		next.deps, next.poll, next.timeout = r.deps, r.poll, r.timeout
		r.Reactor = next
	}
	r.db, err = r.host.Journal.Open(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, r.Stop(ctx))
		}
	}()
	deps := r.host.batchDeps(r.db)
	deps.Ledger = r.deps.Ledger
	r.batch, err = openBatch(ctx, deps, r.anchor, batchLog)
	if err != nil {
		return err
	}
	return r.Reactor.Start(ctx)
}
func (r *singleBatch) Stop(ctx context.Context) error {
	err := r.Reactor.Stop(ctx)
	if r.db != nil {
		err = errors.Join(err, r.db.Close())
		r.db = nil
	}
	return err
}
