package batchbft

import (
	"context"
	"errors"
	"github.com/lengzhao/GoChainKit/storage/backend"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/node"
	"github.com/lengzhao/GoChainKit/replication"
)

// Pause a successful response at the consumer. No errors or fabricated
// blocks. A second path may deliver the very same block in this window.
type delayedDelivery struct {
	ExchangeRouter
	id                     core.ID
	entered, release, next chan struct{}
	held                   bool
}

func (d *delayedDelivery) Request(ctx context.Context, peer, route string, raw []byte) ([]byte, error) {
	data, err := d.ExchangeRouter.Request(ctx, peer, route, raw)
	var q query
	if err := wirecodec.Unmarshal(raw, &q); err != nil {
		return nil, err
	}
	if err == nil && q.Block == d.id && !d.held {
		d.held = true
		close(d.entered)
		select {
		case <-d.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else if q.Block == "" && d.held {
		select {
		case d.next <- struct{}{}:
		default:
		}
	}
	return data, err
}

func TestReactorDelivery(t *testing.T) {
	for _, name := range []string{"single", "duplicate", "chainSync"} {
		t.Run(name, func(t *testing.T) {
			peers := map[string]*link{}
			src, dst := member(t, peers, 0), member(t, peers, 20)
			prefix := src.extend(src.genesis, 22, true)
			if dst.extend(dst.genesis, 22, true) != prefix {
				t.Fatal("prefix")
			}
			confirmed, keep := src.tx(0), src.tx(1)
			must(t, dst.pool.Add(dst.ctx, confirmed))
			must(t, dst.pool.Add(dst.ctx, keep))
			target := src.add(prefix, false, confirmed)
			block, err := src.ledger.Block(src.ctx, target)
			must(t, err)
			must(t, src.r.batch.Accept(src.ctx, src.proof(t, Position{0, Precommit}, target)))
			dst.reopen()
			gate := &delayedDelivery{
				ExchangeRouter: dst.r.deps.Router, id: target,
				entered: make(chan struct{}), release: make(chan struct{}), next: make(chan struct{}, 1),
			}
			d := dst.r.host
			d.Router, d.Signer, d.Journal = gate, nil, backend.NewMemory()
			host, err := NewHost(struct{}{}, d)
			must(t, err)
			biz := make(businessSignal)
			runner, err := node.NewRunner(node.RunnerConfig{}, node.RunnerDeps{
				Ledger: dst.importer, Host: testHost{LedgerBound: dst.ledger}, Consensus: biz,
				Resources: []core.Lifecycle{host}, Workers: []node.Worker{host}})
			must(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			ready := make(chan bool, 2)
			done := make(chan struct{})
			var runErr error
			go func() {
				defer close(done)
				runErr = runner.(interface {
					RunReady(context.Context, func(bool)) error
				}).RunReady(ctx, func(b bool) { ready <- b })
			}()
			defer func() { cancel(); <-done }()
			select {
			case up := <-ready:
				if !up {
					t.Fatal("no readiness")
				}
			case <-done:
				t.Fatal("runner stopped before readiness", runErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			await := func(ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-ready:
					t.Fatal("readiness withdrawn before cancellation")
				case <-done:
					t.Fatalf("runner exited early: %v", runErr)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			await(biz)
			await(gate.entered)
			first := host.active.batch
			dst.check(prefix, dst.genesis, false)
			published := func() {
				t.Helper()
				for {
					d, p, e := dst.ledger.Finality(ctx)
					must(t, e)
					if !p && d.To.ID == target {
						if d.From != (chain.Point{ID: dst.genesis}) || d.To.Height != 23 || !status(t, first.journal).Installed {
							t.Fatal("wrong checkpoint or missing install marker")
						}
						return
					}
					select {
					case <-time.After(5 * time.Millisecond):
					case <-done:
						t.Fatal("runner stopped", runErr)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
			}
			switch name {
			case "chainSync":
				for _, m := range []*participant{src, dst} {
					rt := m.r.deps.Router
					if m == dst {
						rt = gate.ExchangeRouter
					}
					syncer, e := replication.NewSync(replication.SyncConfig{Interval: "15ms"}, replication.SyncDeps{
						Router: rt, Rules: m.protocols[0], Ledger: m.ledger, Pool: m.pool, Network: m.link, Importer: m.importer,
					})
					must(t, e)
					sub, stop := context.WithCancel(ctx)
					exited := make(chan error, 1)
					go func() { exited <- syncer.Run(sub) }()
					defer func() {
						stop()
						if e := <-exited; e != nil && !core.PureCancellation(e) {
							t.Error(e)
						}
					}()
				}
				published()
			case "duplicate":
				must(t, dst.importer.Import(ctx, block, nil))
				published()
			}
			close(gate.release)
			published()
			// Observe successive polls after publication, even when another
			// path supplied the block while the successful response was held.
			await(gate.next)
			await(gate.next)
			dst.check(target, target, false)
			tx, err := dst.ledger.Transaction(ctx, confirmed.ID())
			must(t, err)
			receipt, err := dst.ledger.Receipt(ctx, confirmed.ID())
			must(t, err)
			if tx.BlockID != target || receipt.TransactionID != confirmed.ID() {
				t.Fatal("missing canonical confirmation")
			}
			list, err := dst.pool.Candidates(ctx)
			must(t, err)
			if len(list) != 1 || list[0].ID() != keep.ID() {
				t.Fatal("expected only the unconfirmed transaction in the pool")
			}
			select {
			case <-ready:
				t.Fatal("lost readiness before cancellation")
			case <-done:
				t.Fatal("runner stopped", runErr)
			default:
			}
			must(t, ctx.Err())
			cancel()
			<-done
			must(t, runErr)
			select {
			case up := <-ready:
				if up {
					t.Fatal("still ready after stop")
				}
			default:
				t.Fatal("missing readiness withdrawal")
			}
		})
	}
}

type deliveryLedger struct {
	BatchLedger
	chain.DecisionPreparer
	decision chain.Decision
	pending  bool
	err      error
}

func (l *deliveryLedger) Finality(context.Context) (chain.Decision, bool, error) {
	return l.decision, l.pending, l.err
}

func TestBatchDeliveryGuards(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	prefix := n.extend(n.genesis, 22, true)
	target := n.add(prefix, false)
	block, err := n.ledger.Block(ctx, target)
	must(t, err)
	other := n.build(prefix, true)
	n.decide(target)
	must(t, n.batch.Publish(ctx))
	d, pending, err := n.ledger.Finality(ctx)
	must(t, err)
	if pending {
		t.Fatal("expected acknowledged publication")
	}
	ledger := &deliveryLedger{BatchLedger: n.ledger, DecisionPreparer: n.ledger, decision: d}
	n.batch.deps.Ledger = ledger
	check := func(b core.Block, want error) {
		t.Helper()
		complete, err := n.batch.prepareDelivery(ctx, []core.Block{b})
		if complete != (want == nil) || !errors.Is(err, want) {
			t.Fatalf("complete=%v err=%v, want error %v", complete, err, want)
		}
	}
	check(block, nil)
	check(other, core.ErrConflict)
	ledger.pending = true
	check(block, core.ErrConflict)
	ledger.pending = false
	ledger.err = errors.New("finality read failed")
	check(block, ledger.err)
	ledger.err = nil
	ledger.decision.From.ID = prefix
	check(block, core.ErrConflict)
	ledger.decision = d
	ledger.decision.To.Height++
	check(block, core.ErrConflict)
	ledger.decision = d
	ledger.decision.To.ID = other.ID()
	check(block, core.ErrConflict)
	ledger.decision = d
	ledger.decision.Proof = nil
	check(block, core.ErrConflict)
}
