package replication

import (
	"context"
	"errors"
	"fmt"
	bodycap "github.com/lengzhao/GoChainKit/cap/body"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/cap/observe"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
	"sync"
	"time"
)

// ImportProtocol needs branch validation but never requires proof-of-work.
type ImportProtocol interface {
	core.ProtocolBound
	core.CandidateValidator
	core.BlockValidator
	Parent(core.Block) (core.ID, error)
	Transactions(core.Block) ([]core.Transaction, error)
}

// ReorgPool applies a canonical switch without enumerating pending transactions.
type ReorgPool interface {
	core.PoolRemoval
	Add(context.Context, core.Transaction) error
}

// ImportLedger atomically imports a branch and owns its confirmation index.
type ImportLedger interface {
	core.LedgerReader
	core.TransactionStore
	Import(context.Context, core.ID, core.Block, core.ExecutionResult) (chaincap.BranchChange, error)
}

type ImportDeps struct {
	Materializer bodycap.Materializer `json:"materializer,omitempty"`
	Rules        ImportProtocol       `json:"protocol"`
	Ledger       ImportLedger         `json:"ledger"`
	Executor     core.Executor        `json:"executor"`
	Pool         ReorgPool            `json:"pool"`
	// Observer optionally receives stored, reorganized and rejected blocks.
	// Imports carrying a caller-supplied execution result come from local
	// producers (consensus engines) and count as produced; others as imported.
	Observer observe.ChainObserver `json:"observer,omitempty"`
}

// ImportConfig bounds side blocks per delivering peer. Zero selects the
// default; a negative PeerSideBlocks disables the quota. Ledger-wide limits
// (fork depth, branch work, capacity) belong to the ledger's
// chain.SideBranchAdmission, e.g. storage/kv sideBranches.
type ImportConfig struct {
	// PeerSideBlocks is the number of non-canonical blocks one authenticated
	// peer may cause to be stored per PeerSideWindow (default 256, enough for a
	// full DefaultMaxForkDepth reorg: its side blocks plus the detached ones).
	PeerSideBlocks int `json:"peerSideBlocks,omitempty"`
	// PeerSideWindow is the quota window as a Go duration (default "1m").
	PeerSideWindow string `json:"peerSideWindow,omitempty"`
}

const (
	DefaultPeerSideBlocks = 256
	DefaultPeerSideWindow = time.Minute
	// maxQuotaPeers bounds quota bookkeeping; expired entries are dropped first.
	maxQuotaPeers = 4096
)

type branchImporter struct {
	ImportDeps
	mu        sync.Mutex
	admission chaincap.SideBranchAdmission
	quota     *peerQuota
}

// peerQuota counts side blocks stored per peer in fixed windows.
type peerQuota struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	now    func() time.Time
	peers  map[string]*quotaEntry
}
type quotaEntry struct {
	start time.Time
	used  int
}

func (q *peerQuota) entry(peer string) *quotaEntry {
	now := q.now()
	v, ok := q.peers[peer]
	if ok && now.Sub(v.start) < q.window {
		return v
	}
	if !ok && len(q.peers) >= maxQuotaPeers {
		for k, e := range q.peers {
			if now.Sub(e.start) >= q.window {
				delete(q.peers, k)
			}
		}
		if len(q.peers) >= maxQuotaPeers {
			// Every tracked peer is still within its window: refuse to start
			// tracking another rather than grow without bound.
			return nil
		}
	}
	v = &quotaEntry{start: now}
	q.peers[peer] = v
	return v
}
func (q *peerQuota) exhausted(peer string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	v := q.entry(peer)
	return v == nil || v.used >= q.limit
}
func (q *peerQuota) charge(peer string, n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if v := q.entry(peer); v != nil {
		v.used += n
	}
}

func init() { pluginkit.Register("replication/importer", NewImporter) }
func NewImporter(c ImportConfig, d ImportDeps) (replicationcap.BlockImporter, error) {
	if d.Rules == nil || d.Ledger == nil || d.Executor == nil || d.Pool == nil {
		return nil, fmt.Errorf("import dependencies required")
	}
	if e := core.RequireCompatible(d.Rules.Protocol(), d.Ledger, d.Executor, d.Pool); e != nil {
		return nil, e
	}
	if d.Ledger.LedgerID() == nil {
		return nil, core.ErrLedgerMismatch
	}
	if d.Materializer != nil {
		if e := core.RequireCompatible(d.Rules.Protocol(), d.Materializer); e != nil {
			return nil, e
		}
	}
	p := &branchImporter{ImportDeps: d}
	p.admission, _ = d.Ledger.(chaincap.SideBranchAdmission)
	if c.PeerSideBlocks >= 0 {
		limit, window := c.PeerSideBlocks, DefaultPeerSideWindow
		if limit == 0 {
			limit = DefaultPeerSideBlocks
		}
		if c.PeerSideWindow != "" {
			v, e := time.ParseDuration(c.PeerSideWindow)
			if e != nil || v <= 0 {
				return nil, fmt.Errorf("positive peerSideWindow required")
			}
			window = v
		}
		p.quota = &peerQuota{limit: limit, window: window, now: time.Now, peers: map[string]*quotaEntry{}}
	}
	return p, nil
}

// admit applies side-branch admission before any body fetch or execution. A
// block extending the head is never limited.
func (p *branchImporter) admit(ctx context.Context, b core.Block) (string, error) {
	peer, fromPeer := replicationcap.PeerFrom(ctx)
	if p.admission == nil && (p.quota == nil || !fromPeer) {
		return "", nil
	}
	parent, e := p.Rules.Parent(b)
	if e != nil {
		return "", e
	}
	head, e := p.Ledger.Head(ctx)
	if e != nil {
		return "", localService(e)
	}
	if parent == head {
		return "", nil
	}
	if p.quota != nil && fromPeer && p.quota.exhausted(peer) {
		return "", &chaincap.SideBranchError{Reason: chaincap.SidePeerQuota}
	}
	if p.admission != nil {
		if e = p.admission.AdmitBranch(ctx, parent, b); e != nil {
			if expectedAdmissionError(e) {
				return "", e
			}
			return "", localService(e)
		}
	}
	if fromPeer {
		return peer, nil
	}
	return "", nil
}
func (p *branchImporter) Protocol() core.ProtocolDescriptor { return p.ImportDeps.Rules.Protocol() }
func (p *branchImporter) LedgerID() *core.LedgerIdentity    { return p.Ledger.LedgerID() }

// precheckSeal rejects blocks with invalid consensus evidence before any body
// fetch or execution, when the protocol offers cap/consensus.SealValidator.
func (p *branchImporter) precheckSeal(ctx context.Context, b core.Block) error {
	seals, ok := p.Rules.(consensuscap.SealValidator)
	if !ok {
		return nil
	}
	parent, e := p.Rules.Parent(b)
	if e != nil {
		return e
	}
	pb, e := p.Ledger.Block(ctx, parent)
	if e != nil {
		if replicationcap.OnlyMissing(e) {
			return e
		}
		return localService(e)
	}
	return seals.ValidateSeal(ctx, supervisedChain{p.Ledger}, pb, b)
}
func (p *branchImporter) Import(ctx context.Context, b core.Block, r *core.ExecutionResult) error {
	stored := false
	e := p.importBlock(ctx, b, r, &stored)
	if e != nil && !stored && p.Observer != nil {
		if reason, ok := rejectReason(e); ok {
			p.Observer.BlockRejected(reason)
		}
	}
	return e
}

// rejectReason coarsely classifies an import failure that stored nothing.
// Local service faults and cancellation are not block rejections.
func rejectReason(e error) (string, bool) {
	var local *replicationcap.LocalServiceError
	var committed *core.CommittedError
	if errors.As(e, &local) || errors.As(e, &committed) || errors.Is(e, chaincap.ErrDependency) || errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
		return "", false
	}
	var side *chaincap.SideBranchError
	if errors.As(e, &side) {
		return side.Reason, true
	}
	for _, c := range []struct {
		err    error
		reason string
	}{{core.ErrNotFound, observe.RejectUnknownParent}, {core.ErrAlreadyCommitted, observe.RejectDuplicate}, {core.ErrConflict, observe.RejectConflict}} {
		if onlyExpected(e, func(e error) bool { return e == c.err }) {
			return c.reason, true
		}
	}
	return observe.RejectInvalid, true
}

func (p *branchImporter) importBlock(ctx context.Context, b core.Block, r *core.ExecutionResult, stored *bool) (returnErr error) {
	// Every synced peer serves each new block, so most imports are duplicates.
	// Stored blocks were fully validated; skip the seal check, re-execution and
	// transaction signature checks for them. A failed probe may be the only
	// read of this ID before import, so only a clean miss permits proceeding.
	if have, e := p.Ledger.Block(ctx, b.ID()); e != nil {
		if !replicationcap.OnlyMissing(e) {
			return localService(e)
		}
	} else if have != nil && have.ID() == b.ID() {
		return core.ErrAlreadyCommitted
	}
	if e := p.precheckSeal(ctx, b); e != nil {
		return e
	}
	peer, e := p.admit(ctx, b)
	if e != nil {
		return e
	}
	if p.Materializer != nil {
		if _, err := p.Rules.Transactions(b); err != nil {
			var e error
			b, e = p.Materializer.Materialize(ctx, b)
			if e != nil {
				if errors.Is(e, bodycap.ErrUnavailable) {
					return localService(e)
				}
				return e
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	parent, e := p.Rules.Parent(b)
	if e != nil {
		return e
	}
	pb, e := p.Ledger.Block(ctx, parent)
	if e != nil {
		if replicationcap.OnlyMissing(e) {
			return e
		}
		return localService(e)
	}
	if e = p.Rules.ValidateCandidate(ctx, supervisedChain{p.Ledger}, pb, b); e != nil {
		return e
	}
	var result core.ExecutionResult
	if r != nil {
		result = *r
	} else {
		snap, e := p.Ledger.Snapshot(ctx, parent)
		if e != nil {
			return localService(e)
		}
		result, e = p.Executor.Execute(ctx, snap, b)
		closeErr := snap.Close()
		if closeErr != nil {
			return localService(errors.Join(e, closeErr))
		}
		if e != nil {
			if expectedExecutionError(e) {
				return e
			}
			return localService(e)
		}
		result.BlockID = b.ID()
	}
	if e = p.Rules.ValidateBlock(ctx, supervisedChain{p.Ledger}, pb, b, result); e != nil {
		return e
	}
	change, e := p.Ledger.Import(ctx, parent, b, result)
	if e != nil {
		if expectedCommitError(e) {
			return e
		}
		return localService(e)
	}
	*stored = true
	// Charge the side blocks this import created: the block itself when it
	// stayed off the canonical chain, else the blocks a switch detached. The
	// latter bounds tie-break grinding (for example an authority member
	// re-signing its slot), which the ledger exempts as a preferred switch.
	if peer != "" && p.quota != nil {
		if change.OldHead == change.NewHead {
			p.quota.charge(peer, 1)
		} else if n := len(change.Detached); n > 0 {
			p.quota.charge(peer, n)
		}
	}
	if p.Observer != nil {
		source := observe.SourceImported
		if r != nil {
			source = observe.SourceProduced
		}
		p.Observer.BlockCommitted(source)
		if n := len(change.Detached); n > 0 {
			p.Observer.Reorg(n)
		}
	}
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	ctx = cleanup
	defer func() {
		// Pool maintenance is best effort: a transaction not removed is
		// evicted as consumed at the next refresh, and one not re-admitted
		// from a detached block is resubmitted by its wallet. Running out of
		// the cleanup budget under load therefore must not stop the node
		// (shard 04: 21 members at 200 TPS lost 7 members this way).
		if returnErr != nil && cleanup.Err() != nil && pureCancellation(returnErr) {
			returnErr = nil
		}
		if returnErr != nil {
			var committed *core.CommittedError
			if !errors.As(returnErr, &committed) {
				returnErr = &core.CommittedError{BlockID: b.ID(), Cause: returnErr}
			}
		}
	}()
	// Valid transactions on a stored noncanonical branch must remain eligible
	// for the local chain. Independent miners may never select a weaker branch.
	if change.OldHead == change.NewHead {
		return p.requeue(ctx, []core.Block{b}, nil)
	}
	return p.updatePool(ctx, change)
}

// InstallDecision serializes the durable switch and pool reconciliation with
// ordinary imports. Missing acknowledgement is replayable on the same proof.
func (p *branchImporter) InstallDecision(ctx context.Context, d chaincap.Decision) error {
	ledger, ok := p.Ledger.(chaincap.DecisionLedger)
	if !ok {
		return errors.New("ledger lacks independent finality")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	change, err := ledger.PublishDecision(ctx, d)
	if err != nil {
		return err
	}
	if change.OldHead == change.NewHead {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err = p.updatePool(cleanup, change); err == nil {
		err = ledger.AcknowledgeDecision(cleanup, d.To)
	}
	if err != nil {
		return &core.CommittedError{BlockID: d.To.ID, Cause: err}
	}
	return nil
}

func (p *branchImporter) updatePool(ctx context.Context, change chaincap.BranchChange) error {
	attached := map[core.ID]bool{}
	var ids []core.ID
	for _, block := range change.Attached {
		txs, e := p.Rules.Transactions(block)
		if e != nil {
			return e
		}
		for _, tx := range txs {
			attached[tx.ID()] = true
			ids = append(ids, tx.ID())
		}
	}
	if e := p.Pool.Remove(ctx, ids); e != nil {
		return e
	}
	return p.requeue(ctx, change.Detached, attached)
}

// Detached is tip first; requeue ancestors first so dependent transactions are
// admitted in their original order. Canonical confirmations take precedence.
func (p *branchImporter) requeue(ctx context.Context, blocks []core.Block, attached map[core.ID]bool) error {
	for j := len(blocks) - 1; j >= 0; j-- {
		block := blocks[j]
		txs, e := p.Rules.Transactions(block)
		if e != nil {
			return e
		}
		for _, tx := range txs {
			_, confirmedErr := p.Ledger.Transaction(ctx, tx.ID())
			if confirmedErr != nil && !replicationcap.OnlyMissing(confirmedErr) {
				return confirmedErr
			}
			if !attached[tx.ID()] && confirmedErr != nil {
				if e = p.Pool.Add(ctx, tx); e != nil && !onlyExpected(e, func(e error) bool {
					return e == core.ErrReplacement || e == core.ErrFull || e == core.ErrInvalidTransaction
				}) {
					return e
				}
			}
		}
	}
	return nil
}

// ReserveCandidate charges a peer for a complete uncommitted branch trial.
// Charge before execution, including invalid attempts. No branch admission
// or permission to write the ledger is granted by this method.
func (p *branchImporter) ReserveCandidate(ctx context.Context, count int) error {
	peer, ok := replicationcap.PeerFrom(ctx)
	if !ok || count <= 0 {
		return core.ErrConflict
	}
	if p.quota == nil {
		return nil
	}
	q := p.quota
	q.mu.Lock()
	defer q.mu.Unlock()
	v := q.entry(peer)
	if v == nil || count > q.limit-v.used {
		return &chaincap.SideBranchError{Reason: chaincap.SidePeerQuota}
	}
	v.used += count
	return nil
}
