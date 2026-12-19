package replication

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	messagecap "github.com/lengzhao/GoChainKit/cap/message"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/cap/observe"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/wirecodec"
	"github.com/lengzhao/pluginkit"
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
	locatorHead core.ID
	locator     [][]byte // immutable once published under mu, anchored at locatorHead
	chainHead   core.ID
	chainIDs    []core.ID
	chainPos    map[core.ID]int
	// Latest canonical height claimed by each peer, guarded by mu. Kept only
	// with an Observer and pruned to connected peers every round.
	peerHeights map[string]uint64
	// known holds, per peer, when this node last sent a transaction ID to it
	// or received it from it, guarded by mu. A pooled transaction crosses a
	// link once per ResendAfter instead of every round: re-sending the pool to
	// every peer each interval costs O(peers × pool) signature checks per round
	// and saturates a 21-member mesh at a few transactions per second. The
	// periodic resend recovers entries a peer dropped (full pool, restart);
	// included transactions leave the pool before it. Entries also leave with
	// the transaction (it left the local pool) or the peer (disconnected for a
	// round), after which the peer is served afresh.
	known map[string]map[core.ID]time.Time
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
			p.forgetPeers(peers)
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

// canonicalChain is the canonical chain of one head, by ledger height
// (genesis is 0, the head is height()).
type canonicalChain interface {
	height() uint64
	tip() core.ID
	at(ctx context.Context, h uint64) (core.ID, error)
	// position returns the height of id if it is on this chain.
	position(ctx context.Context, id core.ID) (uint64, bool, error)
}

// cachedChain is the in-memory canonical index (canonicalIndex).
type cachedChain struct {
	ids []core.ID
	pos map[core.ID]int
}

func (c cachedChain) tip() core.ID                                    { return c.ids[len(c.ids)-1] }
func (c cachedChain) height() uint64                                  { return uint64(len(c.ids) - 1) }
func (c cachedChain) at(_ context.Context, h uint64) (core.ID, error) { return c.ids[h], nil }
func (c cachedChain) position(_ context.Context, id core.ID) (uint64, bool, error) {
	i, ok := c.pos[id]
	return uint64(i), ok, nil
}

// indexedChain reads the ledger's persistent height index (chain.AncestorIndex)
// anchored at one head, so a cold start reads O(page) records instead of
// walking the whole chain, and a concurrent reorg never mixes two chains.
type indexedChain struct {
	index chaincap.AncestorIndex
	head  core.ID
	top   uint64
}

func (c indexedChain) tip() core.ID   { return c.head }
func (c indexedChain) height() uint64 { return c.top }
func (c indexedChain) at(ctx context.Context, h uint64) (core.ID, error) {
	return c.index.AncestorAt(ctx, c.head, h)
}
func (c indexedChain) position(ctx context.Context, id core.ID) (uint64, bool, error) {
	h, e := c.index.LedgerHeight(ctx, id)
	if onlyExpected(e, func(err error) bool { return err == core.ErrNotFound }) || e == nil && h > c.top {
		return 0, false, nil
	}
	if e != nil {
		return 0, false, e
	}
	at, e := c.at(ctx, h)
	return h, e == nil && at == id, e
}

// canonical returns the canonical chain at the current head: the ledger's
// height index when it offers one, else the cached in-memory index. Callers
// hold p.mu.
func (p *chainSync) canonical(ctx context.Context) (canonicalChain, error) {
	if index, ok := p.Ledger.(chaincap.AncestorIndex); ok {
		head, e := p.Ledger.Head(ctx)
		if e != nil {
			return nil, e
		}
		top, e := index.LedgerHeight(ctx, head)
		if e == nil {
			return indexedChain{index, head, top}, nil
		}
		if !onlyExpected(e, func(err error) bool { return err == chaincap.ErrNoHeightIndex }) {
			return nil, e
		}
	}
	ids, e := p.canonicalIndex(ctx)
	if e != nil {
		return nil, e
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("empty canonical chain")
	}
	return cachedChain{ids, p.chainPos}, nil
}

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
func (p *chainSync) handle(ctx context.Context, peer string, raw []byte) (out []byte, returnErr error) {
	defer func() {
		var local *replicationcap.LocalServiceError
		if !pureCancellation(returnErr) && errors.As(returnErr, &local) {
			p.reportFatal(local)
		}
	}()
	var req syncMessage
	if e := wirecodec.Unmarshal(raw, &req); e != nil {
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
		if p.isKnown(peer, tx.ID()) {
			continue
		}
		if e = p.Rules.ValidateTransaction(ctx, tx); e != nil {
			return nil, e
		}
		p.markKnown(peer, tx.ID())
		if e = p.admit(ctx, tx); e != nil {
			return nil, e
		}
	}
	chain, e := p.canonical(ctx)
	if e != nil {
		return nil, localService(e)
	}
	// start is the first ascending position to send: just above the highest
	// shared locator, or above the requester's cursor when it is canonical here.
	start := uint64(0)
	for _, loc := range req.Locator {
		// Most peers already share this tip. No older locator or cursor
		// can improve on it, and there is no need to look up their heights.
		if core.ID(loc) == chain.tip() {
			start = chain.height() + 1
			break
		}
		i, ok, e := chain.position(ctx, core.ID(loc))
		if e != nil {
			return nil, localService(e)
		}
		if ok && i+1 > start {
			start = i + 1
		}
	}
	if start <= chain.height() && len(req.Cursor) > 0 {
		i, ok, e := chain.position(ctx, core.ID(req.Cursor))
		if e != nil {
			return nil, localService(e)
		}
		// Another peer may already have advanced our requester past this cursor.
		if ok && i+1 > start {
			start = i + 1
		}
	}
	resp := p.message()
	height := chain.height()
	resp.Height = &height
	for j := start; j <= height && len(resp.Blocks) < 32; j++ {
		id, e := chain.at(ctx, j)
		if e != nil {
			return nil, localService(e)
		}
		b, e := p.Ledger.Block(ctx, id)
		if e != nil {
			return nil, localService(e)
		}
		v, e := p.Rules.EncodeBlock(b)
		if e != nil {
			return nil, localService(e)
		}
		if len(resp.Blocks) > 0 && encodedSize(resp.Blocks)+len(v) > syncPageBytes {
			break
		}
		resp.Blocks = append(resp.Blocks, v)
		resp.Cursor = []byte(id)
		if len(v) > syncPageBytes {
			// A block above the page budget travels alone; refusing it
			// would leave every peer behind it forever (shard 12/16).
			break
		}
	}
	if size := encodedSize(resp.Blocks); size <= syncPageBytes {
		budget := syncResponseBytes - size
		if resp.Transactions, e = p.pendingBytes(ctx, peer, budget); e != nil {
			return nil, localService(e)
		}
	}
	return wirecodec.Marshal(resp)
}
func (p *chainSync) syncPeer(ctx context.Context, peer string, cursor []byte) ([]byte, error) {
	p.mu.Lock()
	chain, e := p.canonical(ctx)
	req := p.message()
	req.Cursor = cursor
	if e == nil {
		if p.locator == nil || p.locatorHead != chain.tip() {
			// Rebuild once per tip, including an equal-height reorg. Never
			// mutate a locator after releasing mu: marshaling occurs outside it.
			locator := [][]byte{[]byte(chain.tip())}
			top := chain.height()
			for j := uint64(1); j < top && e == nil; j = j*2 + 1 {
				var id core.ID
				id, e = chain.at(ctx, top-j)
				if e == nil {
					locator = append(locator, []byte(id))
				}
			}
			if e == nil && top > 0 {
				var genesis core.ID
				genesis, e = chain.at(ctx, 0)
				if e == nil {
					locator = append(locator, []byte(genesis))
				}
			}
			if e == nil {
				p.locatorHead, p.locator = chain.tip(), locator
			}
		}
		req.Locator = p.locator
		if e == nil {
			req.Transactions, e = p.pendingBytes(ctx, peer, 2<<20)
		}
	}
	p.mu.Unlock()
	if e != nil {
		return cursor, localService(e)
	}
	raw, e := wirecodec.Marshal(req)
	if e != nil {
		return cursor, e
	}
	raw, e = p.Router.Request(ctx, peer, SyncRoute, raw)
	if e != nil {
		return cursor, e
	}
	var resp syncMessage
	if e = wirecodec.Unmarshal(raw, &resp); e != nil {
		return cursor, e
	}
	if resp.Descriptor != p.Rules.Protocol() {
		return cursor, fmt.Errorf("incompatible protocol")
	}
	if !pageFits(resp) {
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
			// If the side parent was pruned, retry from our canonical
			// locators instead of requesting the same orphan forever.
			if onlyExpected(e, func(err error) bool { return err == core.ErrNotFound }) {
				return nil, e
			}
			return cursor, e
		}
		cursor = []byte(b.ID())
	}
	for _, v := range resp.Transactions {
		tx, e := p.Rules.DecodeTransaction(v)
		if e != nil {
			return cursor, e
		}
		if p.isKnown(peer, tx.ID()) {
			continue
		}
		if e = p.Rules.ValidateTransaction(ctx, tx); e != nil {
			return cursor, e
		}
		p.markKnown(peer, tx.ID())
		if e = p.admit(ctx, tx); e != nil {
			return cursor, e
		}
	}
	return cursor, nil
}

// A sync page carries up to 32 blocks within syncPageBytes, plus pending
// transactions within syncResponseBytes. A single block larger than the page
// budget is sent alone without transactions: the protocol's DecodeBlock and
// the transport bound its size. Before, such a block was refused with "block
// exceeds sync page budget", so a valid block holding a large contract deploy
// (2.36 MB under a 2 MiB budget) never left its producer and every member that
// included the deploy lost its slot to the others' fill blocks.
const (
	syncPageBytes     = 2 << 20
	syncResponseBytes = 11 << 18
)

func pageFits(m syncMessage) bool {
	if len(m.Blocks) == 1 && len(m.Blocks[0]) > syncPageBytes {
		return len(m.Transactions) == 0
	}
	return len(m.Blocks) <= 32 && encodedSize(m.Blocks) <= syncPageBytes && encodedSize(m.Transactions)+encodedSize(m.Blocks) <= syncResponseBytes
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
func (p *chainSync) pendingBytes(ctx context.Context, peer string, budget int) ([][]byte, error) {
	list := p.Pool.Candidates
	if executable, ok := p.Pool.(core.ExecutableMempool); ok {
		list = executable.Executable
	}
	txs, e := list(ctx)
	if e != nil {
		return nil, e
	}
	p.pruneKnown(peer, txs)
	if len(txs) == 0 {
		return nil, nil
	}
	start := p.gossipOffset % len(txs)
	p.gossipOffset = (start + 1) % len(txs)
	var out [][]byte
	used := 0
	for i := 0; i < len(txs); i++ {
		tx := txs[(start+i)%len(txs)]
		if p.isKnown(peer, tx.ID()) {
			continue
		}
		data, e := p.Rules.EncodeTransaction(tx)
		if e != nil {
			return nil, e
		}
		if len(data) > budget-used {
			continue
		}
		out = append(out, data)
		used += len(data)
		p.markKnown(peer, tx.ID())
	}
	return out, nil
}

// ResendAfter is how long a pooled transaction is not offered again to a peer
// that already sent or received it.
const ResendAfter = 10 * time.Second

// isKnown, markKnown and pruneKnown require mu.
func (p *chainSync) isKnown(peer string, id core.ID) bool {
	at, ok := p.known[peer][id]
	return ok && time.Since(at) < ResendAfter
}
func (p *chainSync) markKnown(peer string, id core.ID) {
	if p.known == nil {
		p.known = map[string]map[core.ID]time.Time{}
	}
	set := p.known[peer]
	if set == nil {
		set = map[core.ID]time.Time{}
		p.known[peer] = set
	}
	set[id] = time.Now()
}

// pruneKnown keeps only IDs still offered by the local pool, bounding each
// set by the pool size.
func (p *chainSync) pruneKnown(peer string, pooled []core.Transaction) {
	set := p.known[peer]
	if len(set) == 0 {
		return
	}
	live := make(map[core.ID]time.Time, len(pooled))
	for _, tx := range pooled {
		if at, ok := set[tx.ID()]; ok {
			live[tx.ID()] = at
		}
	}
	p.known[peer] = live
}

// forgetPeers drops state of peers that are no longer connected, so a
// reconnecting (e.g. restarted, empty-pool) peer is served the pool again.
func (p *chainSync) forgetPeers(peers []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	connected := make(map[string]bool, len(peers))
	for _, peer := range peers {
		connected[peer] = true
	}
	for peer := range p.known {
		if !connected[peer] {
			delete(p.known, peer)
		}
	}
}
