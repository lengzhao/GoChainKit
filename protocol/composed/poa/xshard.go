// Cross-shard source proofs (docs/sharding/protocol.md D10–D12). A claim on a
// destination shard proves that a source block is final with the source's
// own headers and one finality certificate, checked against the platform
// manifest only: the destination runs no light client of the source.
package poa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// DefaultMaxProofHeaders bounds a source proof's header chain. Normally a
// block has its own finalizing certificate (one header); after a finality
// stall the chain spans the stall, 512 slots (~17 min at 2 s).
const DefaultMaxProofHeaders = 512

// ErrNotFinal reports a source block without finality evidence yet; relays
// retry later (protocol.md D13: only finalized messages are claimable).
var ErrNotFinal = errors.New("source block not finalized")

// SourceProof shows Headers[0] is final: Headers is a contiguous parent-linked
// chain Headers[0]..A and Certificate finalizes A (Target is A's child).
type SourceProof struct {
	Headers     []composed.Header
	Certificate Certificate
}

// SourceShard is one shard's identity as derived from the platform manifest.
type SourceShard struct {
	Shard   uint64          `json:"shard"`
	Binding []byte          `json:"binding"`
	Members []valcap.Member `json:"members"`
}
type SourceVerifierConfig struct {
	Shards     []SourceShard `json:"shards"`
	MaxHeaders int           `json:"maxHeaders,omitempty"`
}
type SourceVerifierDeps struct {
	Verifier signer.Verifier `json:"verifier"`
}

// SourceVerifier implements cap/shard.SourceVerifier for PoA finality.
type SourceVerifier struct {
	shards   map[uint64]SourceShard
	max      int
	verifier signer.Verifier
}

func NewSourceVerifier(c SourceVerifierConfig, d SourceVerifierDeps) (*SourceVerifier, error) {
	if d.Verifier == nil || len(c.Shards) == 0 {
		return nil, fmt.Errorf("source verifier: shards and verifier required")
	}
	v := &SourceVerifier{shards: map[uint64]SourceShard{}, max: c.MaxHeaders, verifier: d.Verifier}
	if v.max <= 0 {
		v.max = DefaultMaxProofHeaders
	}
	for _, s := range c.Shards {
		if _, dup := v.shards[s.Shard]; dup || s.Shard == 0 || len(s.Binding) != 32 || len(s.Members) == 0 {
			return nil, fmt.Errorf("source verifier: invalid shard %d", s.Shard)
		}
		s.Binding, s.Members = bytes.Clone(s.Binding), clone(s.Members)
		v.shards[s.Shard] = s
	}
	return v, nil
}

func headerID(h composed.Header) core.ID { return composed.Envelope{Header: h}.ID() }

// VerifySource checks the proof against shard src's manifest identity and
// returns the outbox commitment of the proven block.
func (v *SourceVerifier) VerifySource(ctx context.Context, src uint64, proof []byte) (shardcap.Source, error) {
	s, ok := v.shards[src]
	if !ok {
		return shardcap.Source{}, fmt.Errorf("unknown source shard %d", src)
	}
	var p SourceProof
	if e := jsoncodec.Canonical(proof, &p); e != nil {
		return shardcap.Source{}, fmt.Errorf("source proof: %w", e)
	}
	if len(p.Headers) == 0 || len(p.Headers) > v.max {
		return shardcap.Source{}, fmt.Errorf("source proof: %d headers (max %d)", len(p.Headers), v.max)
	}
	var prev core.ID
	for i, h := range p.Headers {
		if h.Version != 1 || !bytes.Equal(h.Binding, s.Binding) {
			return shardcap.Source{}, fmt.Errorf("source proof: header %d is not on shard %d", i, src)
		}
		if i > 0 && (core.ID(string(h.Parent)) != prev || h.Height != p.Headers[i-1].Height+1) {
			return shardcap.Source{}, fmt.Errorf("source proof: header %d does not extend header %d", i, i-1)
		}
		prev = headerID(h)
	}
	last := p.Headers[len(p.Headers)-1]
	final, ok := p.Certificate.Finalizes()
	if !ok || final.Height != last.Height || core.ID(string(final.ID)) != prev {
		return shardcap.Source{}, fmt.Errorf("source proof: certificate does not finalize the last header")
	}
	if e := VerifyCertificate(ctx, v.verifier, s.Binding, s.Members, p.Certificate); e != nil {
		return shardcap.Source{}, e
	}
	first := p.Headers[0]
	return shardcap.Source{Shard: src, Height: first.Height, Block: headerID(first), Outbox: bytes.Clone(first.Outbox)}, nil
}

var _ shardcap.SourceVerifier = (*SourceVerifier)(nil)

// canonicalTo returns the canonical chain from head down to height floor,
// ascending (index 0 at floor).
func canonicalTo(ctx context.Context, chain core.ChainStore, head core.ID, floor uint64) ([]composed.Envelope, error) {
	var out []composed.Envelope
	for id := head; ; {
		b, e := chain.Block(ctx, id)
		if e != nil {
			return nil, e
		}
		v, e := composed.Unwrap(b)
		if e != nil {
			return nil, e
		}
		out = append(out, v)
		if v.Header.Height <= floor {
			break
		}
		id = core.ID(string(v.Header.Parent))
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// proveFrom builds the proof for chain[i] from the first later certificate
// that finalizes chain[i] or a descendant on this chain.
func proveFrom(chain []composed.Envelope, i int, max int) (SourceProof, error) {
	base := chain[0].Header.Height
	target := chain[i].Header.Height
	for _, v := range chain[i+1:] {
		f, e := HeaderFinality(v)
		if e != nil {
			return SourceProof{}, e
		}
		if f.Certificate == nil {
			continue
		}
		final, ok := f.Certificate.Finalizes()
		if !ok || final.Height < target || final.Height < base {
			continue
		}
		a := int(final.Height - base)
		if a >= len(chain) || !bytes.Equal(final.ID, []byte(chain[a].ID())) {
			continue
		}
		if a-i+1 > max {
			return SourceProof{}, fmt.Errorf("source proof would need %d headers (max %d)", a-i+1, max)
		}
		p := SourceProof{Certificate: *f.Certificate}
		for _, h := range chain[i : a+1] {
			p.Headers = append(p.Headers, h.Header)
		}
		return p, nil
	}
	return SourceProof{}, ErrNotFinal
}

// Outbound collects claims for messages from the canonical, finalized chain of
// a source shard to dst, starting at sequence from. It reads only the source
// ledger, so any untrusted relay can run it. Claims are ordered by sequence
// and hold at most one source block each; at most limit claims are returned.
func Outbound(ctx context.Context, p *composed.Protocol, chain core.ChainStore, dst uint64, from uint64, limit int) ([]shardcap.Claim, error) {
	head, e := chain.Head(ctx)
	if e != nil {
		return nil, e
	}
	hb, e := chain.Block(ctx, head)
	if e != nil {
		return nil, e
	}
	hv, e := composed.Unwrap(hb)
	if e != nil {
		return nil, e
	}
	f, e := HeaderFinality(hv)
	if e != nil {
		return nil, e
	}
	// Walk back from the finalized checkpoint until sequence from is found.
	type found struct {
		height uint64
		msgs   []shardcap.ClaimedMessage
		total  uint32
	}
	var blocks []found
	id := core.ID(string(f.Finalized.ID))
	for done := false; !done && id != ""; {
		b, e := chain.Block(ctx, id)
		if e != nil {
			return nil, e
		}
		v, _ := composed.Unwrap(b)
		if v.Header.Height == 0 {
			break
		}
		id = core.ID(string(v.Header.Parent))
		if len(v.Header.Outbox) == 0 {
			continue
		}
		txs, e := p.Transactions(b)
		if e != nil {
			return nil, e
		}
		receipts := make([]core.Receipt, len(txs))
		for i, t := range txs {
			if receipts[i], e = chain.Receipt(ctx, t.ID()); e != nil {
				return nil, fmt.Errorf("source receipt: %w", e)
			}
		}
		msgs, ids, e := p.Outbox(b, receipts)
		if e != nil {
			return nil, e
		}
		var mine []shardcap.ClaimedMessage
		for i, m := range msgs {
			if m.Dst != dst {
				continue
			}
			if m.Seq <= from {
				done = true
			}
			if m.Seq < from {
				continue
			}
			path, e := shardcap.MerkleProof(ids, i)
			if e != nil {
				return nil, e
			}
			mine = append(mine, shardcap.ClaimedMessage{Message: m, Index: uint32(i), Path: path})
		}
		if len(mine) > 0 {
			blocks = append(blocks, found{v.Header.Height, mine, uint32(len(ids))})
		}
	}
	if len(blocks) == 0 {
		return nil, nil
	}
	// Ascending sequence order; prove each block once.
	for i, j := 0, len(blocks)-1; i < j; i, j = i+1, j-1 {
		blocks[i], blocks[j] = blocks[j], blocks[i]
	}
	canon, e := canonicalTo(ctx, chain, head, blocks[0].height)
	if e != nil {
		return nil, e
	}
	var out []shardcap.Claim
	for _, b := range blocks {
		if len(out) == limit {
			break
		}
		proof, e := proveFrom(canon, int(b.height-canon[0].Header.Height), DefaultMaxProofHeaders)
		if e != nil {
			return nil, e
		}
		raw, e := json.Marshal(proof)
		if e != nil {
			return nil, e
		}
		for start := 0; start < len(b.msgs) && len(out) < limit; start += shardcap.MaxClaimMessages {
			end := min(start+shardcap.MaxClaimMessages, len(b.msgs))
			out = append(out, shardcap.Claim{Proof: raw, Total: b.total, Messages: b.msgs[start:end]})
		}
	}
	return out, nil
}
