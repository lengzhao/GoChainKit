package replication

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	messagecap "github.com/lengzhao/GoChainKit/cap/message"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/cap/observe"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
)

type SyncProtocol interface {
	core.TransactionProtocol
	core.BlockEncoder
	core.BlockDecoder
	Parent(core.Block) (core.ID, error)
}
type SyncConfig struct {
	Interval string `json:"interval"`
}

// SyncLedger is a read-only chain/index view; imports go through BlockImporter.
type SyncLedger interface {
	core.BlockReader
	Head(context.Context) (core.ID, error)
	core.TransactionStore
	core.LedgerBound
}

const SyncRoute = "chain/sync/v1"

// SyncRouter serves and requests pages. Gossip is carried in those pages.
type SyncRouter interface {
	messagecap.Registrar
	messagecap.Requester
}

type SyncDeps struct {
	Router   SyncRouter                   `json:"router"`
	Rules    SyncProtocol                 `json:"protocol"`
	Ledger   SyncLedger                   `json:"ledger"`
	Pool     core.PendingPool             `json:"pool"`
	Network  networkcap.PeerView          `json:"network"`
	Importer replicationcap.BlockImporter `json:"importer"`
	// Observer optionally receives the local and best peer-claimed canonical
	// heights after each sync round.
	Observer observe.SyncObserver `json:"observer,omitempty"`
}
type chainSync struct {
	SyncDeps
	interval     time.Duration
	mu           sync.Mutex
	fatal        chan error
	fatalMu      sync.Mutex
	fatalErrors  []error
	gossipOffset int
	runMu        sync.Mutex
	used         bool
	accepting    bool
	runContext   context.Context
	handlers     sync.WaitGroup
	chain        chainCache
	// Latest canonical height claimed by each peer, guarded by mu. Kept only
	// with an Observer and pruned to connected peers every round.
	peerHeights map[string]uint64
	known       knownTransactions
}

func init() { pluginkit.Register("replication/sync", NewSync) }
func NewSync(c SyncConfig, d SyncDeps) (replicationcap.Replicator, error) {
	interval, e := time.ParseDuration(c.Interval)
	if e != nil || interval <= 0 {
		return nil, fmt.Errorf("positive sync interval required")
	}
	if d.Rules == nil || d.Ledger == nil || d.Pool == nil || d.Network == nil || d.Importer == nil || d.Router == nil {
		return nil, fmt.Errorf("sync dependencies required")
	}
	if e = core.RequireCompatible(d.Rules.Protocol(), d.Ledger, d.Pool, d.Network, d.Importer); e != nil {
		return nil, e
	}
	if bound, ok := d.Router.(core.ProtocolBound); ok {
		if e = core.RequireCompatible(d.Rules.Protocol(), bound); e != nil {
			return nil, e
		}
	}
	if d.Ledger.LedgerID() == nil || d.Importer.LedgerID() != d.Ledger.LedgerID() {
		return nil, core.ErrLedgerMismatch
	}
	return &chainSync{SyncDeps: d, interval: interval, fatal: make(chan error, 1)}, nil
}
func (p *chainSync) Protocol() core.ProtocolDescriptor { return p.Rules.Protocol() }
func (p *chainSync) LedgerID() *core.LedgerIdentity    { return p.Ledger.LedgerID() }
func (p *chainSync) Run(ctx context.Context) (returnErr error) {
	run, cancel := context.WithCancel(ctx)
	p.runMu.Lock()
	if p.used {
		p.runMu.Unlock()
		cancel()
		return core.ErrClosed
	}
	p.used = true
	p.accepting = true
	p.runContext = run
	p.runMu.Unlock()
	defer func() {
		// Add and the transition to stopped share one gate, so Wait cannot race
		// a new handler. Requests already queued on mu are included in the join.
		p.runMu.Lock()
		p.accepting = false
		p.runMu.Unlock()
		cancel()
		p.handlers.Wait()
		p.fatalMu.Lock()
		defer p.fatalMu.Unlock()
		returnErr = errors.Join(append([]error{returnErr}, p.fatalErrors...)...)
	}()
	registration, e := p.Router.Register(SyncRoute, p.serve)
	if e != nil {
		return e
	}
	defer registration.Close()
	tick := time.NewTicker(p.interval)
	defer tick.Stop()

	cursors := map[string][]byte{}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-p.fatal:
			return e
		case <-tick.C:
			peers := p.Network.Peers()
			for _, peer := range peers {
				cursor, e := p.syncPeer(ctx, peer, cursors[peer])
				cursors[peer] = cursor
				if e != nil {
					var local *replicationcap.LocalServiceError
					var committed *core.CommittedError
					if errors.As(e, &local) || errors.As(e, &committed) {
						return e
					}
				}
			}
			p.mu.Lock()
			p.known.forgetPeers(peers)
			p.mu.Unlock()
			if p.Observer != nil {
				p.reportSync(ctx, peers)
			}
		}
	}
}

// reportSync publishes the local canonical height and the best height claimed
// by a connected peer. A local read failure skips the report; the next round
// surfaces it through the normal error path.
func (p *chainSync) reportSync(ctx context.Context, peers []string) {
	p.mu.Lock()
	chain, e := p.canonical(ctx)
	connected := make(map[string]bool, len(peers))
	for _, peer := range peers {
		connected[peer] = true
	}
	var best uint64
	known := false
	for peer, h := range p.peerHeights {
		if !connected[peer] {
			delete(p.peerHeights, peer)
			continue
		}
		if !known || h > best {
			best, known = h, true
		}
	}
	p.mu.Unlock()
	if e != nil {
		return
	}
	p.Observer.SyncStatus(chain.height(), best, known)
}

// serve links request cancellation with service shutdown and rejects new work
// after Run stops. Run revokes its route and joins active handlers.
func (p *chainSync) serve(ctx context.Context, from string, raw []byte) ([]byte, error) {
	p.runMu.Lock()
	if !p.accepting {
		p.runMu.Unlock()
		return nil, core.ErrClosed
	}
	p.handlers.Add(1)
	run := p.runContext
	p.runMu.Unlock()
	defer p.handlers.Done()
	request, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(run, cancel)
	defer stop()
	defer cancel()
	return p.handle(request, from, raw)
}
func (p *chainSync) reportFatal(e error) {
	p.fatalMu.Lock()
	p.fatalErrors = append(p.fatalErrors, e)
	p.fatalMu.Unlock()
	select {
	case p.fatal <- e:
	default:
	}
}
