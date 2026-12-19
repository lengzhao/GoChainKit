package poa

import (
	"bytes"
	"container/list"
	"context"
	"encoding/binary"
	"fmt"
	"sync"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// Shard committees omit the duplicated height and view. Count allows a reader
// to interpret a producer index even when a term changes the number of seats.
func (c ConsensusV2) forHeader(h composed.Header, n int) []byte {
	if h.Version != composed.ShardHeaderVersion {
		return c.Encode()
	}
	out := binary.BigEndian.AppendUint16(nil, uint16(n))
	out = append(out, c.MemberSet[:]...)
	if c.Announce != nil {
		out = shardcap.AppendMembers(out, c.Announce)
	}
	return out
}

func HeaderCommittee(h composed.Header) (ConsensusV2, error) {
	if h.Version != composed.ShardHeaderVersion {
		return DecodeConsensusV2(h.Consensus)
	}
	c := ConsensusV2{Height: h.Height}
	if len(h.Consensus) < 34 {
		return c, fmt.Errorf("missing shard committee")
	}
	n := int(binary.BigEndian.Uint16(h.Consensus))
	if n == 0 || n > MaxCertificateMembers {
		return c, fmt.Errorf("invalid committee size")
	}
	copy(c.MemberSet[:], h.Consensus[2:34])
	if len(h.Consensus) > 34 {
		ms, tail, e := shardcap.ReadMembers(h.Consensus[34:])
		if e != nil || len(tail) > 0 || len(ms) != n || setID(shardcap.SetID(ms)) != c.MemberSet {
			return c, fmt.Errorf("invalid committee announcement")
		}
		c.Announce = ms
	}
	return c, nil
}

// Confirmations is a single-branch, in-memory view of ordinary signatures.
// It never locks fork choice or contributes to a block commitment.
type Confirmations struct {
	mu sync.Mutex
	w  *signatureWindow
}
type signatureWindow struct {
	id      core.ID
	height  uint64
	binding core.ID
	set     [32]byte
	quorum  int
	latest  map[uint16]*list.Element
	order   list.List // newest distinct signer first, at most quorum entries
	cp      Checkpoint
}
type slotVote struct {
	signer uint16
	parent Checkpoint
}

func (w *signatureWindow) add(v slotVote, newest bool) {
	if old := w.latest[v.signer]; old != nil {
		if !newest {
			return
		}
		w.order.Remove(old)
	}
	if newest {
		w.latest[v.signer] = w.order.PushFront(v)
	} else {
		w.latest[v.signer] = w.order.PushBack(v)
	}
	if w.order.Len() > w.quorum {
		old := w.order.Back()
		delete(w.latest, old.Value.(slotVote).signer)
		w.order.Remove(old)
	}
	if w.order.Len() == w.quorum {
		w.cp = w.order.Back().Value.(slotVote).parent
	}
}

func voteAt(b composed.Envelope) ([32]byte, int, *slotVote, error) {
	h := b.Header
	if h.Version != composed.ShardHeaderVersion || len(h.Parent) != 32 {
		return [32]byte{}, 0, nil, fmt.Errorf("expected shard header with parent")
	}
	c, err := HeaderCommittee(h)
	if err != nil {
		return [32]byte{}, 0, nil, err
	}
	n := int(binary.BigEndian.Uint16(h.Consensus))
	if composed.IsEmpty(b) {
		return c.MemberSet, Quorum(n), nil, nil
	}
	if len(b.Proof) == 0 || len(h.Producer) != 2 || int(binary.BigEndian.Uint16(h.Producer)) != Proposer(h.Height, 0, n) {
		return [32]byte{}, 0, nil, fmt.Errorf("invalid signed slot")
	}
	return c.MemberSet, Quorum(n), &slotVote{binary.BigEndian.Uint16(h.Producer), Checkpoint{Height: h.Height - 1, ID: bytes.Clone(h.Parent)}}, nil
}
func window(b composed.Envelope) *signatureWindow {
	return &signatureWindow{id: b.ID(), height: b.Header.Height, binding: core.ID(b.Header.Binding), latest: make(map[uint16]*list.Element)}
}
func (w *signatureWindow) extend(b composed.Envelope) error {
	set, q, v, err := voteAt(b)
	if err != nil {
		return err
	}
	if w.set != set || w.quorum != q {
		w.order.Init()
		clear(w.latest)
		w.set, w.quorum = set, q
	}
	if v != nil {
		w.add(*v, true)
	}
	w.id, w.height = b.ID(), b.Header.Height
	return nil
}

// observe follows imports without loading ancestors inside the storage write.
// A side branch starts its own window. Until it has quorum a reader can
// reconstruct the previous checkpoint from its exact parent hashes.
func (t *Confirmations) observe(b composed.Envelope) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if b.Header.Height == 0 {
		t.w = window(b)
		t.w.cp = checkpointOf(b)
		return
	}
	if t.w != nil && t.w.id == b.ID() {
		return
	}
	if !t.w.parentOf(b) {
		t.w = window(b)
	}
	if err := t.w.extend(b); err != nil {
		t.w = nil
	}
}
func (w *signatureWindow) parentOf(b composed.Envelope) bool {
	return w != nil && w.height+1 == b.Header.Height && w.id == core.ID(b.Header.Parent) && w.binding == core.ID(b.Header.Binding)
}
func (w *signatureWindow) checkpoint() Checkpoint {
	return Checkpoint{Height: w.cp.Height, ID: bytes.Clone(w.cp.ID)}
}

// Update advances in constant time for a direct child. On a cold start or
// branch switch, walk only to the nearest quorum or genesis. Never combine
// distinct committees, even if an old roster is elected again.
func (t *Confirmations) Update(ctx context.Context, head composed.Envelope, load func(core.ID) (composed.Envelope, error)) (Checkpoint, error) {
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, err
	}
	if head.Header.Height > 0 && !composed.IsEmpty(head) && len(head.Proof) == 0 {
		return Checkpoint{}, fmt.Errorf("missing producer signature")
	}
	t.mu.Lock()
	if t.w != nil && len(t.w.cp.ID) > 0 {
		if t.w.id == head.ID() {
			defer t.mu.Unlock()
			return t.w.checkpoint(), nil
		}
		if t.w.parentOf(head) {
			defer t.mu.Unlock()
			if err := t.w.extend(head); err != nil {
				return Checkpoint{}, err
			}
			return t.w.checkpoint(), nil
		}
	}
	// Do not hold a shard lock across remote header reads.
	var priorID core.ID
	prior := t.w
	if prior != nil {
		priorID = prior.id
	}
	t.mu.Unlock()
	active := window(head)
	scan := active
	for head.Header.Height > 0 {
		if err := ctx.Err(); err != nil {
			return Checkpoint{}, err
		}
		set, q, v, err := voteAt(head)
		if err != nil {
			return Checkpoint{}, err
		}
		if scan.quorum != 0 && (scan.set != set || scan.quorum != q) {
			scan = window(head)
		}
		scan.set, scan.quorum = set, q
		if v != nil {
			scan.add(*v, false)
		}
		if len(scan.cp.ID) > 0 {
			active.cp = scan.cp
			break
		}
		h := head.Header
		head, err = load(core.ID(h.Parent))
		if err != nil {
			return Checkpoint{}, err
		}
		if head.Header.Height != h.Height-1 || head.ID() != core.ID(h.Parent) || !bytes.Equal(h.Binding, head.Header.Binding) {
			return Checkpoint{}, fmt.Errorf("invalid confirmation ancestry")
		}
	}
	if head.Header.Height == 0 {
		active.cp = checkpointOf(head)
	}
	cp := active.checkpoint()
	t.mu.Lock()
	if t.w == prior && (prior == nil || prior.id == priorID) {
		t.w = active
	}
	t.mu.Unlock()
	return cp, nil
}
func Confirmed(ctx context.Context, head composed.Envelope, load func(core.ID) (composed.Envelope, error)) (Checkpoint, error) {
	return new(Confirmations).Update(ctx, head, load)
}
func (c *Choice) cachedConfirmation(id core.ID) (uint64, core.ID, bool) {
	t := &c.confirmations
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.w == nil || t.w.id != id || len(t.w.cp.ID) == 0 {
		return 0, "", false
	}
	return t.w.cp.Height, core.ID(t.w.cp.ID), true
}

// NewConfirmationReader keeps replay separate from the importer's branch cache.
func (c *Choice) NewConfirmationReader(chain core.ChainStore) (shardcap.ConfirmationReader, error) {
	if chain == nil {
		return nil, fmt.Errorf("poa: confirmation chain required")
	}
	var replay Confirmations
	return func(ctx context.Context, head core.ID) (uint64, core.ID, error) {
		if h, id, hit := c.cachedConfirmation(head); hit {
			return h, id, nil
		}
		load := func(id core.ID) (composed.Envelope, error) {
			b, err := chain.Block(ctx, id)
			if err != nil {
				return composed.Envelope{}, err
			}
			return composed.Unwrap(b)
		}
		env, err := load(head)
		if err != nil {
			return 0, "", err
		}
		if env.Header.Version != composed.ShardHeaderVersion {
			return 0, "", fmt.Errorf("expected shard header")
		}
		cp, err := replay.Update(ctx, env, load)
		return cp.Height, core.ID(cp.ID), err
	}, nil
}
