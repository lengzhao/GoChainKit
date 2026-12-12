package replication

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	messagecap "github.com/lengzhao/GoChainKit/cap/message"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/cap/observe"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
	"sync"
	"time"
)

type SyncProtocol interface {
	core.TransactionProtocol
	core.BlockCodec
	Parent(core.Block) (core.ID, error)
}
type SyncConfig struct {
	Interval string `json:"interval"`
}

// SyncLedger is a read-only chain/index view; imports go through BlockImporter.
type SyncLedger interface {
	core.ChainStore
	core.TransactionStore
	core.LedgerBound
}

const SyncRoute = "chain/sync/v1"

type SyncDeps struct {
	Router   messagecap.MessageRouter     `json:"router"`
	Rules    SyncProtocol                 `json:"protocol"`
	Ledger   SyncLedger                   `json:"ledger"`
	Pool     core.Mempool                 `json:"pool"`
	Network  networkcap.Network           `json:"network"`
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
	// Canonical index cache, guarded by mu; see canonicalIndex.
	chainHead core.ID
	chainIDs  []core.ID
	chainPos  map[core.ID]int
	// Latest canonical height claimed by each peer, guarded by mu. Kept only
	// with an Observer and pruned to connected peers every round.
	peerHeights map[string]uint64
}

func init() { pluginkit.Register("sync/chain", NewSync) }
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
	chain, e := p.canonicalIndex(ctx)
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
	if e != nil || len(chain) == 0 {
		return
	}
	p.Observer.SyncStatus(uint64(len(chain)-1), best, known)
}

// serve links request cancellation with service shutdown and rejects new work
// after Run stops. Run revokes its route and joins active handlers.
func (p *chainSync) serve(ctx context.Context, _ string, raw []byte) ([]byte, error) {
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
	return p.handle(request, raw)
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

type syncMessage struct {
	Descriptor   core.ProtocolDescriptor
	Cursor       []byte
	Locator      [][]byte
	Blocks       [][]byte
	Transactions [][]byte
	// Height is the responder's canonical height (genesis is 0). Optional and
	// unauthenticated: older peers omit it, and it is used for monitoring only.
	Height *uint64 `json:",omitempty"`
}

func (p *chainSync) message() syncMessage { return syncMessage{Descriptor: p.Rules.Protocol()} }

// canonicalIndex returns the canonical chain IDs in ascending order (genesis
// first) and keeps a cached index updated from the previous head: only blocks
// above the last common ancestor are read, so serving a peer request no longer
// walks and decodes the whole chain. Callers hold p.mu and must not retain or
// modify the returned slice after releasing it. On error the cache is unchanged.
func (p *chainSync) canonicalIndex(ctx context.Context) ([]core.ID, error) {
	head, e := p.Ledger.Head(ctx)
	if e != nil {
		return nil, e
	}
	if p.chainIDs != nil && head == p.chainHead {
		return p.chainIDs, nil
	}
	var path []core.ID // new canonical suffix, head first
	seen := map[core.ID]bool{}
	keep := 0
	for id := head; id != ""; {
		if i, ok := p.chainPos[id]; ok {
			keep = i + 1
			break
		}
		if seen[id] {
			return nil, fmt.Errorf("ancestry cycle")
		}
		seen[id] = true
		if e = ctx.Err(); e != nil {
			return nil, e
		}
		b, e := p.Ledger.Block(ctx, id)
		if e != nil {
			return nil, e
		}
		path = append(path, id)
		if id, e = p.Rules.Parent(b); e != nil {
			return nil, e
		}
	}
	if p.chainPos == nil {
		p.chainPos = map[core.ID]int{}
	}
	for _, old := range p.chainIDs[keep:] {
		delete(p.chainPos, old)
	}
	ids := p.chainIDs[:keep:keep] // never overwrite a slice handed out earlier
	for j := len(path) - 1; j >= 0; j-- {
		p.chainPos[path[j]] = len(ids)
		ids = append(ids, path[j])
	}
	p.chainIDs, p.chainHead = ids, head
	return ids, nil
}
func (p *chainSync) handle(ctx context.Context, raw []byte) (out []byte, returnErr error) {
	defer func() {
		var local *replicationcap.LocalServiceError
		if !pureCancellation(returnErr) && errors.As(returnErr, &local) {
			p.reportFatal(local)
		}
	}()
	var req syncMessage
	if e := json.Unmarshal(raw, &req); e != nil {
		return nil, e
	}
	if req.Descriptor != p.Rules.Protocol() {
		return nil, fmt.Errorf("incompatible protocol")
	}
	if encodedSize(req.Transactions) > 2<<20 || len(req.Locator) > 128 {
		return nil, fmt.Errorf("oversized sync request")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	for _, v := range req.Transactions {
		tx, e := p.Rules.DecodeTransaction(v)
		if e != nil {
			return nil, e
		}
		if e = p.Rules.ValidateTransaction(ctx, tx); e != nil {
			return nil, e
		}
		if e = p.admit(ctx, tx); e != nil {
			return nil, e
		}
	}
	chain, e := p.canonicalIndex(ctx)
	if e != nil {
		return nil, localService(e)
	}
	// start is the first ascending position to send: just above the highest
	// shared locator, or above the requester's cursor when it is canonical here.
	start := 0
	for _, loc := range req.Locator {
		if i, ok := p.chainPos[core.ID(loc)]; ok && i+1 > start {
			start = i + 1
		}
	}
	if len(req.Cursor) > 0 {
		if i, ok := p.chainPos[core.ID(req.Cursor)]; ok {
			start = i + 1
		}
	}
	resp := p.message()
	if len(chain) > 0 {
		height := uint64(len(chain) - 1)
		resp.Height = &height
	}
	for j := start; j < len(chain) && len(resp.Blocks) < 32; j++ {
		b, e := p.Ledger.Block(ctx, chain[j])
		if e != nil {
			return nil, localService(e)
		}
		v, e := p.Rules.EncodeBlock(b)
		if e != nil {
			return nil, localService(e)
		}
		if encodedSize(resp.Blocks)+len(v) > 2*1024*1024 {
			if len(resp.Blocks) == 0 {
				return nil, fmt.Errorf("block exceeds sync page budget")
			}
			break
		}
		resp.Blocks = append(resp.Blocks, v)
		resp.Cursor = []byte(chain[j])
	}
	resp.Transactions, e = p.pendingBytes(ctx, (11<<18)-encodedSize(resp.Blocks))
	if e != nil {
		return nil, localService(e)
	}
	return json.Marshal(resp)
}
func (p *chainSync) syncPeer(ctx context.Context, peer string, cursor []byte) ([]byte, error) {
	p.mu.Lock()
	chain, e := p.canonicalIndex(ctx)
	req := p.message()
	req.Cursor = cursor
	if e == nil {
		// Exponentially spaced locators from the head, then genesis.
		for j, step := 0, 1; j < len(chain); j, step = j+step, step*2 {
			req.Locator = append(req.Locator, []byte(chain[len(chain)-1-j]))
		}
		if len(chain) > 0 {
			req.Locator = append(req.Locator, []byte(chain[0]))
		}
		req.Transactions, e = p.pendingBytes(ctx, 2<<20)
	}
	p.mu.Unlock()
	if e != nil {
		return cursor, localService(e)
	}
	raw, e := json.Marshal(req)
	if e != nil {
		return cursor, e
	}
	raw, e = p.Router.Request(ctx, peer, SyncRoute, raw)
	if e != nil {
		return cursor, e
	}
	var resp syncMessage
	if e = json.Unmarshal(raw, &resp); e != nil {
		return cursor, e
	}
	if resp.Descriptor != p.Rules.Protocol() {
		return cursor, fmt.Errorf("incompatible protocol")
	}
	if len(resp.Blocks) > 32 || encodedSize(resp.Blocks) > 2*1024*1024 || encodedSize(resp.Transactions)+encodedSize(resp.Blocks) > 11<<18 {
		return cursor, fmt.Errorf("oversized block page")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Observer != nil && resp.Height != nil {
		if p.peerHeights == nil {
			p.peerHeights = map[string]uint64{}
		}
		p.peerHeights[peer] = *resp.Height
	}
	for _, v := range resp.Blocks {
		b, e := p.Rules.DecodeBlock(v)
		if e != nil {
			return cursor, e
		}
		if e = p.Importer.Import(replicationcap.WithPeer(ctx, peer), b, nil); e != nil && !onlyExpected(e, func(e error) bool { return e == core.ErrAlreadyCommitted }) {
			return cursor, e
		}
		cursor = []byte(b.ID())
	}
	for _, v := range resp.Transactions {
		tx, e := p.Rules.DecodeTransaction(v)
		if e != nil {
			return cursor, e
		}
		if e = p.Rules.ValidateTransaction(ctx, tx); e != nil {
			return cursor, e
		}
		if e = p.admit(ctx, tx); e != nil {
			return cursor, e
		}
	}
	return cursor, nil
}
func encodedSize(values [][]byte) int {
	n := 0
	for _, v := range values {
		n += len(v)
	}
	return n
}

func (p *chainSync) admit(ctx context.Context, tx core.Transaction) error {
	_, e := p.Ledger.Transaction(ctx, tx.ID())
	if e == nil {
		return nil
	}
	if !onlyExpected(e, func(e error) bool { return e == core.ErrNotFound }) {
		return localService(e)
	}
	e = p.Pool.Add(ctx, tx)
	if e == nil || onlyExpected(e, func(e error) bool { return e == core.ErrFull || e == core.ErrInvalidTransaction }) {
		return nil
	}
	return localService(e)
}

// pendingBytes rotates the starting candidate so a full pool cannot starve
// later transactions. The request budget accommodates a maximal KV transaction.
// Pools exposing core.ExecutableMempool propagate only executable entries, so
// entries deferred locally are not relayed for peers to hold.
func (p *chainSync) pendingBytes(ctx context.Context, budget int) ([][]byte, error) {
	list := p.Pool.Candidates
	if executable, ok := p.Pool.(core.ExecutableMempool); ok {
		list = executable.Executable
	}
	txs, e := list(ctx)
	if e != nil {
		return nil, e
	}
	if len(txs) == 0 {
		return nil, nil
	}
	start := p.gossipOffset % len(txs)
	p.gossipOffset = (start + 1) % len(txs)
	var out [][]byte
	used := 0
	for i := 0; i < len(txs); i++ {
		tx := txs[(start+i)%len(txs)]
		data, e := p.Rules.EncodeTransaction(tx)
		if e != nil {
			return nil, e
		}
		if len(data) > budget-used {
			continue
		}
		out = append(out, data)
		used += len(data)
	}
	return out, nil
}
