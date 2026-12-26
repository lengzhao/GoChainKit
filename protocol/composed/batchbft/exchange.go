package batchbft

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

const (
	route    = "batchbft/exchange/v1"
	pageSize = 64
	maxPage  = 512 << 10
)

type query struct {
	Height   uint64 `cbor:",omitempty"` // historical block height
	H        uint64 `cbor:",omitempty"` // explicit historical checkpoint, zero for live exchange
	Instance [32]byte
	Offset   uint64
	Block    core.ID // empty requests a page of original votes
}

type page struct {
	Instance      [32]byte
	Best          core.ID // hint only, no claimed score
	Decision, POL Proof
	Votes         []Vote
}

// Always include the decision and valid POL, even for a peer still paging
// through earlier rounds. A cursor is only an optimization, never evidence.
func (j *Journal) page(offset uint64) (page, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed {
		return page{}, ErrRecover
	}
	s := &j.state
	if s.Conflict.Value != "" {
		return page{}, ErrConflict
	}
	p := page{Instance: j.committee.id, Best: s.Best}
	if e := s.Decision; e.Value != "" {
		p.Decision = s.rows[Position{e.Round, Precommit}].proof(e.Value)
	}
	if e := s.Valid; e.Value != "" {
		p.POL = s.rows[Position{e.Round, Prevote}].proof(e.Value)
	}
	if offset < uint64(len(s.relay)) {
		p.Votes = slices.Clone(s.relay[offset:min(offset+pageSize, uint64(len(s.relay)))])
	}
	return p, nil
}

// Only failures of our own ledger reads can stop this node. The handler
// signals its owner without closing the registration it is running under.
func (r *Reactor) readFailure(err error) error {
	if replication.OnlyExpected(err, func(e error) bool {
		return e == core.ErrNotFound || e == context.Canceled || e == context.DeadlineExceeded
	}) {
		return err
	}
	err = localFailure(err)
	r.failInbound(err)
	return err
}

// Serving is also available while Start is recovering. Never hold
// a journal or group lock while waiting on another node.
func (r *Reactor) serve(ctx context.Context, from string, raw []byte) ([]byte, error) {
	var q query
	if from == "" || len(raw) > 256 || wirecodec.Unmarshal(raw, &q) != nil {
		return nil, core.ErrConflict
	}
	if q.H != 0 {
		return r.serveArchive(ctx, q)
	}
	if q.Height != 0 || q.Instance != r.batch.journal.committee.id {
		return nil, core.ErrConflict
	}
	if q.Block == "" {
		p, err := r.batch.journal.page(q.Offset)
		if err != nil {
			return nil, err
		}
		return wirecodec.Marshal(p)
	}
	if q.Offset != 0 || len(q.Block) != sha256.Size {
		return nil, core.ErrConflict
	}
	if raw := r.batch.journal.candidateBlock(q.Block); raw != nil {
		return raw, nil
	}
	r.reads.RLock()
	defer r.reads.RUnlock()
	if r.inbound.Err() != nil {
		return nil, core.ErrClosed
	}
	b, err := r.deps.Ledger.Block(ctx, q.Block)
	if err != nil {
		return nil, r.readFailure(err)
	}
	p := r.batch.Checkpoint()
	e, err := composed.Unwrap(b)
	if err != nil || e.Header.Height <= p.F || e.Header.Height > p.H {
		return nil, core.ErrConflict
	}
	anchor, err := r.deps.Ledger.AncestorAt(ctx, q.Block, p.F)
	if err != nil {
		return nil, r.readFailure(err)
	}
	if anchor != p.Anchor {
		return nil, core.ErrConflict
	}
	return r.batch.deps.Protocol.EncodeBlock(b)
}

func (r *Reactor) request(ctx context.Context, peer string, q query) ([]byte, error) {
	q.Instance = r.batch.journal.committee.id
	raw, err := wirecodec.Marshal(q)
	if err != nil {
		return nil, err
	}
	return r.deps.Router.Request(ctx, peer, route, raw)
}

// Preserve the live v1 query. A peer that has moved on may still have the
// installed proof and canonical blocks. A stale live cursor never applies
// to an archived proof.
func (r *Reactor) syncRequest(ctx context.Context, peer string, q query, height uint64) ([]byte, error) {
	reply, err := r.request(ctx, peer, q)
	if err == nil || ctx.Err() != nil || core.PureCancellation(err) || deliveryFailure(err) || replication.OnlyMissing(err) {
		return reply, err
	}
	return r.request(ctx, peer, query{H: r.batch.Checkpoint().H, Height: height, Block: q.Block})
}

func relayable(v Vote) bool {
	return v.Member < Members && (v.Value == "" || len(v.Value) == sha256.Size) && len(v.Signature) <= 4096
}

// Duplicate ballots are already authenticated by local journal replay. Never
// relay replacement bytes supplied by a peer for a known ballot.
func (j *Journal) knownVotes(votes []Vote) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, v := range votes {
		if !j.state.known(v) {
			return false
		}
	}
	return true
}

// Discard invalid remote input before mutating the batch. Errors from a
// verified append (including uncertain commits) belong to the local host.
func (r *Reactor) receive(ctx context.Context, p page) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.batch
	j := b.journal
	for _, proof := range []Proof{p.Decision, p.POL} {
		if len(proof) == 0 || len(proof) > Members || slices.ContainsFunc(proof, func(v Vote) bool { return !relayable(v) }) {
			continue
		}
		if !j.knownVotes(proof) && j.committee.VerifyProof(ctx, proof) == nil {
			if err := b.Accept(ctx, proof); err != nil {
				return err
			}
		}
	}
	for _, v := range p.Votes {
		if !relayable(v) || j.knownVotes([]Vote{v}) || j.committee.Verify(ctx, v) != nil {
			continue
		}
		if err := b.Receive(ctx, v); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Each sweep retries missing histories independently of the vote cursor.
// Revisit all original votes after reaching the tail (including mixed quorums).
func (r *Reactor) syncPeer(ctx context.Context, peer string, offset uint64) (uint64, error) {
	raw, err := r.syncRequest(ctx, peer, query{Offset: offset}, 0)
	var p page
	if err != nil || len(raw) > maxPage || wirecodec.Unmarshal(raw, &p) != nil || p.Instance != r.batch.journal.committee.id || len(p.Votes) > pageSize {
		return offset, ctx.Err()
	}
	if err = r.receive(ctx, p); err != nil {
		return offset, err
	}
	next := uint64(0)
	if len(p.Votes) == pageSize {
		next = offset + pageSize
	}
	st, err := r.batch.Status()
	if err != nil {
		return next, err
	}
	if st.Decision.Value != "" {
		return next, r.fetch(ctx, peer, st.Decision.Value, true)
	}
	ids := []core.ID{st.Valid.Value, st.Proposal, st.Lock.Value, p.Best}
	for i, id := range ids {
		if len(id) == sha256.Size && !slices.Contains(ids[:i], id) && !r.batch.journal.hasHistory(id) {
			if err = r.fetch(ctx, peer, id, false); err != nil {
				return next, err
			}
		}
	}
	return next, nil
}

// A local failure takes priority even when joined with a duplicate,
// a side-branch refusal or an invalid peer candidate.
func deliveryFailure(err error) bool {
	if err == nil {
		return false
	}
	var local *replication.LocalServiceError
	var committed *core.CommittedError
	return errors.As(err, &local) || errors.As(err, &committed) || errors.Is(err, core.ErrCommitUnknown)
}

// Preserve cancellation and existing fault markers when annotating a
// trusted ledger failure. This is never applied to arbitrary peer input.
func localFailure(err error) error {
	if err == nil || deliveryFailure(err) || core.PureCancellation(err) {
		return err
	}
	return &replication.LocalServiceError{Cause: err}
}

func onlyDuplicate(err error) bool {
	return replication.OnlyExpected(err, func(e error) bool { return e == core.ErrAlreadyCommitted })
}

func onlySideRefusal(err error, reason string) bool {
	return replication.OnlyExpected(err, func(e error) bool {
		side, ok := e.(*chain.SideBranchError)
		return ok && (reason == "" || side.Reason == reason)
	})
}

// The importer verifies untrusted input as well as consulting the ledger.
// Keep transaction rejections distinct from the errors in their causes.
func importFailure(err error) error {
	if deliveryFailure(err) {
		return err
	}
	if replication.OnlyMissing(err) || replication.OnlyExpected(err, func(e error) bool {
		_, tx := e.(*core.TransactionError)
		return tx || e == chain.ErrDependency
	}) {
		return nil
	}
	if core.PureCancellation(err) {
		return err
	}
	var side *chain.SideBranchError
	if errors.Is(err, core.ErrAlreadyCommitted) || errors.Is(err, core.ErrNotFound) || errors.Is(err, chain.ErrDependency) ||
		errors.As(err, &side) && !onlySideRefusal(err, "") {
		return localFailure(err)
	}
	return nil
}

// Follow exact parent IDs backwards, stopping at a local block. Only a
// certified suffix may use recovery admission. Normal importer execution,
// seal checks and peer quotas still apply to every delivered block.
func (r *Reactor) fetch(ctx context.Context, peer string, id core.ID, decided bool) error {
	if r.batch.journal.hasHistory(id) {
		return nil
	}
	p := r.batch.Checkpoint()
	var suffix []core.Block
	for height := p.H; height > p.F; height-- {
		if _, err := r.deps.Ledger.Block(ctx, id); err == nil {
			break
		} else if !replication.OnlyMissing(err) {
			return localFailure(err)
		}
		raw, err := r.syncRequest(ctx, peer, query{Block: id}, height)
		if err != nil {
			return ctx.Err()
		}
		b, err := r.batch.deps.Protocol.DecodeBlock(raw)
		if err != nil || b.ID() != id {
			return nil
		}
		e, err := composed.Unwrap(b)
		if err != nil || e.Header.Height != height || core.ID(e.Header.Binding) != p.Chain {
			return nil
		}
		suffix = append(suffix, b)
		id, err = r.batch.deps.Protocol.Parent(b)
		if err != nil {
			return nil
		}
	}
	anchor, err := r.deps.Ledger.AncestorAt(ctx, id, p.F)
	if err != nil {
		if replication.OnlyMissing(err) {
			return nil
		}
		return localFailure(err)
	}
	if anchor != p.Anchor {
		return nil
	}
	slices.Reverse(suffix)
	if decided && len(suffix) > 0 {
		if complete, err := r.batch.prepareDelivery(ctx, suffix); err != nil || complete {
			return err
		}
	}
	ctx = replication.WithPeer(ctx, peer)
	for i, b := range suffix {
		err = r.deps.Importer.Import(ctx, b, nil)
		if err == nil || onlyDuplicate(err) {
			continue
		}
		if failure := importFailure(err); failure != nil {
			return failure
		}
		if !decided && onlySideRefusal(err, chain.SideForkDepth) {
			err = r.stage(ctx, suffix[i:])
			if _, rejected := err.(rejectedCandidate); rejected || err == errCandidate || onlySideRefusal(err, "") {
				return ctx.Err()
			}
			return err
		}
		return ctx.Err() // invalid block or temporary admission refusal
	}
	return r.batch.Refresh(ctx)
}
