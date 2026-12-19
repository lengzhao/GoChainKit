package account

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// Encoded size limits. Claims carry source headers and a finality
// certificate, so they get their own bound (protocol.md D4 "按种类限长").
const (
	MaxTransactionBytes = 4096
	MaxClaimBytes       = 1 << 20
)

// ShardConfig places the engine in a sharded platform (protocol.md D2/D5).
type ShardConfig struct {
	// Platform is the 32-byte PlatformID: the stable platform identity,
	// independent of which shards exist (topology is dynamic, see Layout).
	Platform []byte
	ID       uint64
	// Governance enables stake voting over this shard's children and the
	// execution of member changes from its parent (governance.go).
	Governance *GovernanceConfig `json:",omitempty"`
	// Election enables candidate vaults and term elections (vault.go).
	Election *ElectionConfig `json:",omitempty"`
	// Management enables the shard management contract; root shard only.
	Management *Management `json:",omitempty"`
}

// ShardNetwork is the composed network name of shard id (protocol.md D2).
func ShardNetwork(platform []byte, id uint64) string {
	return "gck-shard/" + hex.EncodeToString(platform) + "/" + strconv.FormatUint(id, 10)
}

// checkShardConfig binds the shard settings to the network name, which the
// composed genesis binding already commits to.
func checkShardConfig(c Config) error {
	if c.Shard == nil {
		if c.Verifier != nil {
			return fmt.Errorf("claim verifier requires shard configuration")
		}
		return nil
	}
	s := c.Shard
	if len(s.Platform) != shardcap.HashSize || s.ID == 0 {
		return fmt.Errorf("invalid shard configuration")
	}
	if s.Management != nil {
		if s.ID != RootShard {
			return fmt.Errorf("only the root shard hosts the management contract")
		}
		if err := s.Management.validate(); err != nil {
			return err
		}
	}
	if c.Network != ShardNetwork(s.Platform, s.ID) {
		return fmt.Errorf("shard network must be %s", ShardNetwork(s.Platform, s.ID))
	}
	if s.Election != nil {
		if s.Governance != nil {
			return fmt.Errorf("term elections cannot use parent-directed member changes")
		}
		if err := s.Election.validate(); err != nil {
			return err
		}
	}
	if s.Governance != nil {
		return s.Governance.validate()
	}
	return nil
}

// neighbor reports whether the engine follows the neighbor protocol
// (cross-shard.md D9–D11) rather than the legacy claim flow.
func (e *Engine) neighbor() bool { return e.shard != nil && e.verifier == nil }

// checkKind applies the stateless chain-selection rules of protocol.md D4–D8
// so pools, builders and importers reject misdirected transactions alike.
// The signed Shard selects the executing chain; no address implies a shard.
// A transaction another shard would accept fails with WrongShardError.
func (e *Engine) checkKind(t Transaction) error {
	if t.isGovernance() && (e.shard == nil || e.shard.Governance == nil) {
		return fmt.Errorf("governance transactions are not enabled on this chain")
	}
	// A neighbor's account votes or registers without elections on its own shard.
	if t.isVault() && (e.shard == nil || e.shard.Election == nil && t.DstShard == nil) {
		return fmt.Errorf("vault transactions are not enabled on this chain")
	}
	if e.shard == nil {
		if t.Kind != KindTransfer && !t.isContract() {
			return fmt.Errorf("cross-shard transaction on an unsharded chain")
		}
		if t.Shard != nil && *t.Shard != 0 {
			return fmt.Errorf("transaction for shard %d on an unsharded chain", *t.Shard)
		}
		return nil
	}
	if t.Shard == nil {
		return fmt.Errorf("transaction shard required on a sharded platform")
	}
	shard := *t.Shard
	// Which shards exist is dynamic: routing checks the destination against
	// the block's activation table (Layout.Route).
	self := e.shard.ID
	if shard == 0 {
		return fmt.Errorf("shard 0 is reserved for single chains")
	}
	if t.DstShard != nil && *t.DstShard == 0 {
		return fmt.Errorf("transaction to shard 0")
	}
	if err := e.checkManagementKind(t); err != nil {
		return err
	}
	if t.Kind == KindClaim && e.verifier == nil {
		return fmt.Errorf("claims are not part of the neighbor protocol: blocks credit inbound transfers themselves")
	}
	if t.Kind == KindClaim {
		msgs := t.Claim.Messages
		dst, src := msgs[0].Dst, msgs[0].Src
		if shard != dst {
			return fmt.Errorf("claim shard %d is not its destination %d", shard, dst)
		}
		for i, m := range msgs {
			if m.Dst != dst || m.Src != src || m.Src == dst || m.Src == 0 {
				return fmt.Errorf("claim messages need one foreign source and one destination shard")
			}
			if m.Seq != msgs[0].Seq+uint64(i) {
				return fmt.Errorf("claim sequence numbers must be consecutive")
			}
		}
	}
	if shard != self {
		return &WrongShardError{Shard: self, Expected: shard}
	}
	return nil
}

// checkClaimShape is the stateless part of claim validity: claims are unsigned
// and carry nothing but the claim payload.
func checkClaimShape(t Transaction) error {
	if t.Nonce != 0 || !t.Amount.IsZero() || !t.Fee.IsZero() || t.To != (assetcap.Address{}) || len(t.PublicKey) != 0 || len(t.Signature) != 0 {
		return fmt.Errorf("invalid claim transaction")
	}
	c := t.Claim
	if c == nil || len(c.Proof) == 0 || len(c.Messages) == 0 || len(c.Messages) > shardcap.MaxClaimMessages || c.Total == 0 {
		return fmt.Errorf("invalid claim payload")
	}
	for _, m := range c.Messages {
		if err := m.Validate(); err != nil {
			return err
		}
		if m.Index >= c.Total || len(m.Path) > 64 {
			return fmt.Errorf("invalid claim inclusion path")
		}
	}
	return nil
}

func cloneClaim(c *shardcap.Claim) *shardcap.Claim {
	if c == nil {
		return nil
	}
	out := &shardcap.Claim{Proof: bytes.Clone(c.Proof), Total: c.Total, Messages: make([]shardcap.ClaimedMessage, len(c.Messages))}
	for i, m := range c.Messages {
		m.TxID = bytes.Clone(m.TxID)
		// Keep nil as nil: the clone must encode, and so hash, identically.
		if m.Path != nil {
			path := make([][]byte, len(m.Path))
			for j, p := range m.Path {
				path[j] = bytes.Clone(p)
			}
			m.Path = path
		}
		out.Messages[i] = m
	}
	return out
}

func seqKey(prefix string, shard uint64) string {
	return prefix + string(binary.BigEndian.AppendUint64(nil, shard))
}
func outboxKey(dst uint64) string { return seqKey("shard/outbox/", dst) }
func inboxKey(src uint64) string  { return seqKey("shard/inbox/", src) }

const supplyKey = "shard/supply"

// readSeq returns the next sequence number stored at k (1 when absent).
func readSeq(ctx context.Context, state getter, k string) (uint64, error) {
	data, ok, err := state.Get(ctx, k)
	if err != nil || !ok {
		return 1, err
	}
	if len(data) != 8 {
		return 0, fmt.Errorf("corrupt shard sequence")
	}
	return binary.BigEndian.Uint64(data), nil
}

// emit assigns the next outbox sequence number for the recipient's shard and
// returns the message committed through this transaction's receipt.
func (e *Engine) emit(ctx context.Context, state store, tx core.Transaction, sender assetcap.Address, t Transaction) (shardcap.Message, error) {
	dst := *t.DstShard
	seq, err := readSeq(ctx, state, outboxKey(dst))
	if err != nil {
		return shardcap.Message{}, err
	}
	if err := state.Set(ctx, outboxKey(dst), binary.BigEndian.AppendUint64(nil, seq+1)); err != nil {
		return shardcap.Message{}, err
	}
	return shardcap.Message{Src: e.shard.ID, Dst: dst, Seq: seq, From: sender, To: t.To, Amount: t.Amount, TxID: []byte(tx.ID())}, nil
}

func claimError(tx core.Transaction, d core.TransactionDisposition, f string, a ...any) error {
	return &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf(f, a...)}
}

// order classifies a claim against the inbox: consumed sequence numbers are
// rejected (each (Src,Seq) is credited once), later ones wait for the gap.
func order(tx core.Transaction, c *shardcap.Claim, next uint64) (gap uint64, err error) {
	first := c.Messages[0].Seq
	if first < next {
		return 0, claimError(tx, core.TransactionRejected, "claim from shard %d seq %d already delivered (next %d)", c.Messages[0].Src, first, next)
	}
	return first - next, nil
}

// verifyClaim checks the source proof and every message's inclusion path.
func (e *Engine) verifyClaim(ctx context.Context, tx core.Transaction, c *shardcap.Claim) error {
	src := c.Messages[0].Src
	source, err := e.verifier.VerifySource(ctx, src, c.Proof)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return claimError(tx, core.TransactionRejected, "claim source proof: %v", err)
	}
	if source.Shard != src {
		return claimError(tx, core.TransactionRejected, "claim source proof is for shard %d", source.Shard)
	}
	for _, m := range c.Messages {
		if !shardcap.VerifyMerkle(source.Outbox, m.ID(e.shard.Platform), m.Index, c.Total, m.Path) {
			return claimError(tx, core.TransactionRejected, "claim message %d/%d not in source outbox", m.Src, m.Seq)
		}
	}
	return nil
}

// executeClaim credits a verified, in-order claim and advances the inbox.
func (e *Engine) executeClaim(ctx context.Context, state store, tx core.Transaction, t Transaction) (assetcap.Amount, error) {
	c := t.Claim
	src := c.Messages[0].Src
	next, err := readSeq(ctx, state, inboxKey(src))
	if err != nil {
		return assetcap.Amount{}, err
	}
	gap, err := order(tx, c, next)
	if err != nil {
		return assetcap.Amount{}, err
	}
	// Verify before deferring so a forged future claim is dropped, not kept.
	if err = e.verifyClaim(ctx, tx, c); err != nil {
		return assetcap.Amount{}, err
	}
	if gap != 0 {
		return assetcap.Amount{}, claimError(tx, core.TransactionDeferred, "claim from shard %d waits for seq %d", src, next)
	}
	var total assetcap.Amount
	for _, m := range c.Messages {
		balance, nonce, err := read(ctx, state, m.To)
		if err != nil {
			return assetcap.Amount{}, err
		}
		if balance, err = balance.Add(m.Amount); err != nil {
			return assetcap.Amount{}, claimError(tx, core.TransactionRejected, "recipient balance overflow")
		}
		if total, err = total.Add(m.Amount); err != nil {
			return assetcap.Amount{}, claimError(tx, core.TransactionRejected, "claim total overflow")
		}
		if err := state.Set(ctx, key(m.To), encodeAccount(balance, nonce)); err != nil {
			return assetcap.Amount{}, err
		}
	}
	return total, state.Set(ctx, inboxKey(src), binary.BigEndian.AppendUint64(nil, next+uint64(len(c.Messages))))
}

// admitClaim verifies a claim at head so invalid ones never reach a block.
func (e *Engine) admitClaim(ctx context.Context, s core.StateReader, tx core.Transaction, t Transaction) (core.Admission, error) {
	c := t.Claim
	src := c.Messages[0].Src
	next, err := readSeq(ctx, view.New(s), inboxKey(src))
	if err != nil {
		return core.Admission{}, err
	}
	gap, err := order(tx, c, next)
	if err != nil {
		return core.Admission{}, err
	}
	if err = e.verifyClaim(ctx, tx, c); err != nil {
		return core.Admission{}, err
	}
	return core.Admission{Deferred: gap != 0, Sender: "shard/claim/" + strconv.FormatUint(uint64(src), 10), Gap: gap}, nil
}

// Supply is a shard's cumulative cross-shard and fee flow since genesis.
// Platform-wide: Σ balances + Σ stake + Σ Burned + Σ Out − Σ In = Σ genesis
// allocations, where Σ stake is each shard's total stake (ReadStake).
// Each total is a 16-byte amount.
type Supply struct {
	Out, In, Burned assetcap.Amount
}

type supplyFlow struct{ out, in, burned assetcap.Amount }

func addSupply(ctx context.Context, state store, f supplyFlow) error {
	if f == (supplyFlow{}) {
		return nil
	}
	data, ok, err := state.Get(ctx, supplyKey)
	if err != nil {
		return err
	}
	var s Supply
	if ok {
		if s, err = decodeSupply(data); err != nil {
			return err
		}
	}
	// Cumulative flows are checked: a long-lived shard whose total would
	// pass 2^128-1 fails the block instead of wrapping.
	if s.Out, err = s.Out.Add(f.out); err != nil {
		return fmt.Errorf("shard outflow total: %w", err)
	}
	if s.In, err = s.In.Add(f.in); err != nil {
		return fmt.Errorf("shard inflow total: %w", err)
	}
	if s.Burned, err = s.Burned.Add(f.burned); err != nil {
		return fmt.Errorf("shard burned total: %w", err)
	}
	return state.Set(ctx, supplyKey, s.Burned.Append(s.In.Append(s.Out.Bytes())))
}
func decodeSupply(data []byte) (Supply, error) {
	const n = assetcap.AmountSize
	if len(data) != 3*n {
		return Supply{}, fmt.Errorf("corrupt shard supply")
	}
	out, _ := assetcap.AmountFromBytes(data[:n])
	in, _ := assetcap.AmountFromBytes(data[n : 2*n])
	burned, _ := assetcap.AmountFromBytes(data[2*n:])
	return Supply{out, in, burned}, nil
}

func getSeq(ctx context.Context, s core.StateReader, k string) (uint64, error) {
	data, err := s.Get(ctx, []byte(k))
	if err == core.ErrNotFound {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	if len(data) != 8 {
		return 0, fmt.Errorf("corrupt shard sequence")
	}
	return binary.BigEndian.Uint64(data), nil
}

// NextOutbound is the sequence number the next message to dst will get; all
// lower ones have been emitted.
func NextOutbound(ctx context.Context, s core.StateReader, dst uint64) (uint64, error) {
	return getSeq(ctx, s, outboxKey(dst))
}

// NextInbound is the next sequence number expected from src; all lower ones
// have been credited.
func NextInbound(ctx context.Context, s core.StateReader, src uint64) (uint64, error) {
	return getSeq(ctx, s, inboxKey(src))
}

// ReadSupply reads the shard's cumulative supply flow.
func ReadSupply(ctx context.Context, s core.StateReader) (Supply, error) {
	data, err := s.Get(ctx, []byte(supplyKey))
	if err == core.ErrNotFound {
		return Supply{}, nil
	}
	if err != nil {
		return Supply{}, err
	}
	return decodeSupply(data)
}

// OutboxMessages implements cap/shard.Outbox: the messages committed by one
// block, in execution order, recovered from xtransfer receipts.
func (e *Engine) OutboxMessages(receipts []core.Receipt) ([]shardcap.Message, error) {
	var out []shardcap.Message
	for _, r := range receipts {
		if len(r.Data) == 0 || r.Data[0] != KindXTransfer {
			continue
		}
		m, err := shardcap.DecodeMessage(r.Data[1:])
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// PlatformID is the platform binding of message IDs; nil when unsharded.
func (e *Engine) PlatformID() []byte {
	if e.shard == nil {
		return nil
	}
	return bytes.Clone(e.shard.Platform)
}

var _ shardcap.Outbox = (*Engine)(nil)

// ClaimTransaction wraps a claim for the destination shard's chain.
func ClaimTransaction(chain core.ID, c shardcap.Claim) (core.Transaction, error) {
	if len(c.Messages) == 0 {
		return nil, fmt.Errorf("invalid claim payload")
	}
	dst := c.Messages[0].Dst
	return Wrap(Transaction{Kind: KindClaim, Shard: &dst, Claim: &c}, chain)
}

// MessageStatus reports the delivery state of message (src→dst, seq) from the
// source's head and finalized states and the destination's head and finalized
// states (protocol.md D13). Each reader may be nil when unavailable; the
// result is the furthest state the provided readers prove.
func MessageStatus(ctx context.Context, src, dst uint64, seq uint64, srcHead, srcFinal, dstHead, dstFinal core.StateReader) (shardcap.Status, error) {
	steps := []struct {
		s      core.StateReader
		read   func(context.Context, core.StateReader, uint64) (uint64, error)
		shard  uint64
		status shardcap.Status
	}{
		{dstFinal, NextInbound, src, shardcap.StatusDelivered},
		{dstHead, NextInbound, src, shardcap.StatusIncluded},
		{srcFinal, NextOutbound, dst, shardcap.StatusFinalized},
		{srcHead, NextOutbound, dst, shardcap.StatusSent},
	}
	for _, step := range steps {
		if step.s == nil {
			continue
		}
		next, err := step.read(ctx, step.s, step.shard)
		if err != nil {
			return "", err
		}
		if next > seq {
			return step.status, nil
		}
	}
	return shardcap.StatusUnknown, nil
}

// receiptEnvelope tags the receipt of a cross-shard transfer under the
// neighbor protocol: the tag, then the encoded first-hop envelope.
const receiptEnvelope uint8 = 6

// block returns the shard input of the block env executes, nil off sharded
// chains and for contexts without one (queries, pools of plain chains).
func (e *Engine) block(env model.ExecutionContext) (*shardcap.Block, error) {
	c, ok := env.(shardcap.BlockContext)
	if !ok || env == nil {
		return nil, nil
	}
	b := c.ShardBlock()
	if b == nil {
		return nil, nil
	}
	if e.shard == nil {
		// Without shard configuration the engine sends nothing, so only a
		// credit could reach it.
		if len(b.Credits) != 0 {
			return nil, fmt.Errorf("unsharded account engine cannot credit inbound messages")
		}
		return nil, nil
	}
	if b.Layout == nil || b.Layout.Shard != e.shard.ID || !bytes.Equal(b.Layout.Platform[:], e.shard.Platform) {
		return nil, fmt.Errorf("block shard input belongs to another chain")
	}
	return b, nil
}

// creditTransfer adds an inbound transfer to its recipient.
func (e *Engine) creditTransfer(ctx context.Context, st store, m shardcap.Envelope) (assetcap.Amount, error) {
	t, err := shardcap.DecodeTransfer(m.Payload)
	if err != nil {
		return assetcap.Amount{}, err
	}
	balance, nonce, err := read(ctx, st, t.To)
	if err != nil {
		return assetcap.Amount{}, err
	}
	// The platform supply fits one amount, so the sum cannot overflow on a
	// valid history; an overflow means corrupt input.
	if balance, err = balance.Add(t.Amount); err != nil {
		return assetcap.Amount{}, fmt.Errorf("inbound credit overflows the recipient balance")
	}
	return t.Amount, st.Set(ctx, key(t.To), encodeAccount(balance, nonce))
}

func addAmount(a, b assetcap.Amount) (assetcap.Amount, error) { return a.Add(b) }

// route builds the first-hop envelope of cross-shard transfer t. Until
// multi-hop forwarding is executed (S6) the destination must be a live
// neighbor, which then credits it K slots later.
func (e *Engine) route(tx core.Transaction, sender assetcap.Address, t Transaction, b *shardcap.Block) (shardcap.Envelope, error) {
	if b == nil {
		return shardcap.Envelope{}, fmt.Errorf("cross-shard transfer outside a sharded block")
	}
	var id [shardcap.HashSize]byte
	if len(tx.ID()) != len(id) {
		return shardcap.Envelope{}, fmt.Errorf("transaction ID must be %d bytes", len(id))
	}
	copy(id[:], tx.ID())
	payload := shardcap.Transfer{From: sender, To: t.To, Amount: t.Amount}.Encode()
	m, err := b.Layout.Route(b.Slot, shardcap.KindTransfer, id, *t.DstShard, payload)
	if err != nil {
		return shardcap.Envelope{}, err
	}
	if m.NextHop != m.Dst {
		return shardcap.Envelope{}, fmt.Errorf("shard %d is not a neighbor of shard %d", m.Dst, e.shard.ID)
	}
	return m, nil
}

// admitRules applies the height- and layout-dependent rules a pool can check
// against the next block: the fee in force and, for a cross-shard transfer,
// its route.
func (e *Engine) admitRules(t Transaction, next model.ExecutionContext) error {
	rule, err := e.feesAt(next)
	if err != nil {
		return err
	}
	if err := e.checkFee(t, rule); err != nil {
		return err
	}
	b, err := e.block(next)
	if err != nil || b == nil || t.Kind != KindXTransfer && !(t.isVault() && t.DstShard != nil) {
		return err
	}
	kind, payload := shardcap.KindTransfer, shardcap.Transfer{To: t.To, Amount: t.Amount}.Encode()
	switch t.Kind {
	case KindDelegate:
		kind = shardcap.KindStake
	case KindCandidate:
		kind, payload = shardcap.KindCandidate, shardcap.Registration{Amount: t.Amount, Nonce: t.Nonce, Member: t.Candidate.Member, Proof: t.Candidate.Proof}.Encode()
	}
	m, err := b.Layout.Route(b.Slot, kind, [shardcap.HashSize]byte{}, *t.DstShard, payload)
	if err == nil && m.NextHop != m.Dst {
		err = fmt.Errorf("shard %d is not a neighbor of shard %d", m.Dst, e.shard.ID)
	}
	return err
}

// ReceiptEnvelope returns the first-hop message, if this is a neighbor send.
func ReceiptEnvelope(data []byte) (shardcap.Envelope, bool, error) {
	if len(data) == 0 || data[0] != receiptEnvelope {
		return shardcap.Envelope{}, false, nil
	}
	m, err := shardcap.DecodeEnvelope(data[1:])
	return m, true, err
}

// OutboundEnvelopes implements cap/shard.Outbound: the envelopes one block's
// receipts send, in execution order.
func (e *Engine) OutboundEnvelopes(receipts []core.Receipt) ([]shardcap.Envelope, error) {
	var out []shardcap.Envelope
	for _, r := range receipts {
		ms, err := ReceiptMessages(r.Data)
		if err != nil {
			return nil, err
		}
		out = append(out, ms...)
	}
	return out, nil
}

var _ shardcap.Outbound = (*Engine)(nil)
