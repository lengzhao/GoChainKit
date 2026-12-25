package c1

import (
	"bytes"
	"context"
	"errors"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// CandidateLedger can verify a complete history without importing it. No
// uncommitted block becomes an ancestor for ordinary imports or fork choice.
// VerifyCandidate must identify trusted dependency faults with
// replication.LocalServiceError. Other validation failures reject the history.
type CandidateLedger interface {
	BatchLedger
	DecisionPreparer
	VerifyCandidate(context.Context, chain.Point, []core.Block) error
	CheckCandidateSpace(context.Context, int) error
}

// CandidateBudget reserves work against the authenticated peer's side quota.
type CandidateBudget interface {
	ReserveCandidate(context.Context, int) error
}

const (
	maxTrialBytes  = 128 << 20 // cumulative encoded histories per journal
	maxTrialBlocks = 1024
)

var errCandidate = errors.New("unusable C1 candidate")

// A validation rejection is one outcome. Keep its cause for journal replay
// without treating a separate, joined storage error as a rejection.
type rejectedCandidate struct{ error }

func (e rejectedCandidate) Unwrap() []error { return []error{errCandidate, e.error} }

// Only deep forks use this event. Keep ordinary history replay strict about
// the presence and exact bytes of every committed block.
func (j *Journal) applyCandidate(ctx context.Context, e event) error {
	p, s := j.committee.point, &j.state
	if !j.batch || s.Decision.Value != "" || len(e.Body) > maxTrialBytes-s.trialBytes || s.trialBlocks+int(p.H-p.F) > maxTrialBlocks {
		return errCandidate
	}
	if _, exists := s.histories[e.Value]; exists {
		return errDuplicate
	}
	h, ok := j.deps.History.(historyReader)
	if !ok {
		return ErrRecover
	}
	l, ok := h.ledger.(CandidateLedger)
	if !ok {
		return ErrRecover
	}
	var raw [][]byte
	if err := wirecodec.Unmarshal([]byte(e.Body), &raw); err != nil || uint64(len(raw)) != p.H-p.F {
		return errCandidate
	}
	blocks := make([]core.Block, len(raw))
	parent := p.Anchor
	var score uint64
	for i, data := range raw {
		b, err := h.protocol.DecodeBlock(data)
		if err != nil {
			return errCandidate
		}
		v, err := composed.Unwrap(b)
		if err != nil || core.ID(v.Header.Parent) != parent || v.Header.Height != p.F+uint64(i)+1 || core.ID(v.Header.Binding) != p.Chain || len(v.Header.Timeout) != 0 {
			return errCandidate
		}
		if !composed.IsPlaceholder(v) {
			if len(v.Proof) == 0 {
				return errCandidate
			}
			score++
		}
		blocks[i], parent = b, b.ID()
	}
	// A bare hint can only consume durable space for a strict improvement.
	// Equal or lower histories need an authenticated proposal or POL.
	if parent != e.Value || s.Best != "" && score <= s.histories[s.Best].score && parent != s.Proposal && parent != s.Valid.Value {
		return errCandidate
	}
	if err := l.VerifyCandidate(ctx, chain.Point{ID: p.Anchor, Height: p.F}, blocks); err != nil {
		if deliveryFailure(err) {
			return err
		}
		return rejectedCandidate{err}
	}
	if s.trialData == nil {
		s.trialData = map[core.ID][]byte{}
	}
	for i, b := range blocks {
		s.trialData[b.ID()] = raw[i]
	}
	s.trialBlocks += len(blocks)
	s.trialBytes += len(e.Body)
	s.keepHistory(parent, history{e.Body, score})
	return nil
}

func (s *state) keepHistory(id core.ID, h history) {
	s.histories[id] = h
	if s.Best == "" || h.score > s.histories[s.Best].score {
		s.Best = id
	}
}

func (j *Journal) candidateBlock(id core.ID) []byte {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed || j.state.Conflict.Value != "" {
		return nil
	}
	return bytes.Clone(j.state.trialData[id])
}

// Called only on a depth refusal. Rebuild the entire F+1..H sequence,
// including any prefix that was already available before the request.
func (r *Reactor) stage(ctx context.Context, suffix []core.Block) error {
	b := r.batch
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.Checkpoint()
	l := r.candidates
	if len(suffix) == 0 || len(suffix) > int(p.H-p.F) {
		return errCandidate
	}
	j := b.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed {
		return ErrRecover
	}
	if j.state.Decision.Value != "" {
		return nil
	}
	f, pending, err := l.Finality(ctx)
	if err != nil {
		return err
	}
	if pending || f.To.ID != p.Anchor || f.To.Height != p.F {
		return core.ErrConflict
	}
	if err = l.CheckCandidateSpace(ctx, j.state.trialBlocks+int(p.H-p.F)); err != nil {
		return err
	}
	if err = r.budget.ReserveCandidate(ctx, len(suffix)); err != nil {
		return err
	}
	raw := make([][]byte, p.H-p.F)
	start := len(raw) - len(suffix)
	id := suffix[len(suffix)-1].ID()
	cur := id
	remaining := maxTrialBytes - j.state.trialBytes
	for i := len(raw) - 1; i >= 0; i-- {
		var block core.Block
		if i >= start {
			block = suffix[i-start]
		} else {
			block, err = l.Block(ctx, cur)
			if err != nil {
				return err
			}
		}
		raw[i], err = r.deps.Protocol.EncodeBlock(block)
		if err != nil {
			return err
		}
		remaining -= len(raw[i])
		if remaining < 0 {
			return errCandidate
		}
		cur, err = r.deps.Protocol.Parent(block)
		if err != nil {
			return err
		}
	}
	body, err := wirecodec.Marshal(raw)
	if err != nil {
		return err
	}
	_, err = j.append(ctx, event{Kind: "candidate", Value: id, Body: string(body)})
	return err
}

// After a certificate restore directly from the durable staged history.
// Peer work was charged at staging. An interrupted import resumes through
// ordinary duplicate detection, with the same exact certified path.
func (b *Batch) restoreCandidate(ctx context.Context, e Evidence) error {
	b.journal.mu.Lock()
	_, staged := b.journal.state.trialData[e.Value]
	b.journal.mu.Unlock()
	if !staged {
		return nil
	}
	if _, err := b.deps.Ledger.Block(ctx, e.Value); !replication.OnlyMissing(err) {
		return localFailure(err)
	}
	importer, ok := b.deps.Importer.(replication.BlockImporter)
	if !ok {
		return ErrRecover
	}
	body, ok := b.History(e.Value)
	if !ok {
		return ErrRecover
	}
	var raw [][]byte
	if err := wirecodec.Unmarshal(body, &raw); err != nil {
		return err
	}
	blocks := make([]core.Block, len(raw))
	for i, data := range raw {
		v, err := b.deps.Protocol.DecodeBlock(data)
		if err != nil {
			return err
		}
		blocks[i] = v
	}
	if err := b.prepareRecovery(ctx, e, blocks); err != nil {
		return err
	}
	for _, block := range blocks {
		if err := importer.Import(ctx, block, nil); err != nil && !onlyDuplicate(err) {
			return err
		}
	}
	return nil
}
