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
	"github.com/lengzhao/GoChainKit/internal/asset"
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
	// Platform is the 32-byte PlatformID.
	Platform []byte
	ID       uint64
	Count    uint64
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
	if len(s.Platform) != shardcap.HashSize || s.ID == 0 || s.ID > s.Count {
		return fmt.Errorf("invalid shard configuration")
	}
	if c.Network != ShardNetwork(s.Platform, s.ID) {
		return fmt.Errorf("shard network must be %s", ShardNetwork(s.Platform, s.ID))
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
	self, count := e.shard.ID, e.shard.Count
	if shard == 0 || shard > count {
		return fmt.Errorf("transaction for unknown shard %d", shard)
	}
	if t.DstShard != nil && (*t.DstShard == 0 || *t.DstShard > count) {
		return fmt.Errorf("transaction to unknown shard %d", *t.DstShard)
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
			if m.Dst != dst || m.Src != src || m.Src == dst || m.Src == 0 || m.Src > count {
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
	if t.Nonce != 0 || t.Amount != 0 || t.Fee != 0 || t.To != (assetcap.Address{}) || len(t.PublicKey) != 0 || len(t.Signature) != 0 {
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
func (e *Engine) executeClaim(ctx context.Context, state store, tx core.Transaction, t Transaction) (uint64, error) {
	c := t.Claim
	src := c.Messages[0].Src
	next, err := readSeq(ctx, state, inboxKey(src))
	if err != nil {
		return 0, err
	}
	gap, err := order(tx, c, next)
	if err != nil {
		return 0, err
	}
	// Verify before deferring so a forged future claim is dropped, not kept.
	if err = e.verifyClaim(ctx, tx, c); err != nil {
		return 0, err
	}
	if gap != 0 {
		return 0, claimError(tx, core.TransactionDeferred, "claim from shard %d waits for seq %d", src, next)
	}
	var total uint64
	for _, m := range c.Messages {
		balance, nonce, err := read(ctx, state, m.To)
		if err != nil {
			return 0, err
		}
		if balance, err = asset.Add(balance, m.Amount); err != nil {
			return 0, claimError(tx, core.TransactionRejected, "recipient balance overflow")
		}
		if total, err = asset.Add(total, m.Amount); err != nil {
			return 0, claimError(tx, core.TransactionRejected, "claim total overflow")
		}
		if err := state.Set(ctx, key(m.To), encodeAccount(balance, nonce)); err != nil {
			return 0, err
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
// Platform-wide: Σ balances + Σ Burned + Σ Out − Σ In = Σ genesis allocations.
type Supply struct {
	Out, In, Burned uint64
}

type supplyFlow struct{ out, in, burned uint64 }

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
	// Totals are bounded by the 2^63 genesis supply, so additions cannot wrap.
	s.Out += f.out
	s.In += f.in
	s.Burned += f.burned
	out := binary.BigEndian.AppendUint64(nil, s.Out)
	out = binary.BigEndian.AppendUint64(out, s.In)
	return state.Set(ctx, supplyKey, binary.BigEndian.AppendUint64(out, s.Burned))
}
func decodeSupply(data []byte) (Supply, error) {
	if len(data) != 24 {
		return Supply{}, fmt.Errorf("corrupt shard supply")
	}
	return Supply{binary.BigEndian.Uint64(data), binary.BigEndian.Uint64(data[8:]), binary.BigEndian.Uint64(data[16:])}, nil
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

// credit applies the inbound transfers of b before any transaction (D11):
// each adds its amount to the recipient on this chain, never touching a
// nonce or charging a fee. It returns the total credited.
func (e *Engine) credit(ctx context.Context, st store, b *shardcap.Block) (uint64, error) {
	if b == nil {
		return 0, nil
	}
	var total uint64
	for _, m := range b.Credits {
		if m.Dst != e.shard.ID || m.Kind != shardcap.KindTransfer {
			return 0, fmt.Errorf("inbound message %d/%x is not a transfer to shard %d", m.Origin, m.OriginTx[:4], e.shard.ID)
		}
		t, err := shardcap.DecodeTransfer(m.Payload)
		if err != nil {
			return 0, err
		}
		balance, nonce, err := read(ctx, st, t.To)
		if err != nil {
			return 0, err
		}
		// Platform supply is below 2^63, so neither sum can wrap on a valid
		// history; an overflow means corrupt input.
		if balance, err = asset.Add(balance, t.Amount); err != nil {
			return 0, fmt.Errorf("inbound credit overflows the recipient balance")
		}
		if total, err = asset.Add(total, t.Amount); err != nil {
			return 0, fmt.Errorf("inbound credits overflow")
		}
		if err := st.Set(ctx, key(t.To), encodeAccount(balance, nonce)); err != nil {
			return 0, err
		}
	}
	return total, nil
}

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
	if err != nil || b == nil || t.Kind != KindXTransfer {
		return err
	}
	m, err := b.Layout.Route(b.Slot, shardcap.KindTransfer, [shardcap.HashSize]byte{}, *t.DstShard, shardcap.Transfer{To: t.To, Amount: t.Amount}.Encode())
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
		m, ok, err := ReceiptEnvelope(r.Data)
		if !ok {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

var _ shardcap.Outbound = (*Engine)(nil)
