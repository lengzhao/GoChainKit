package account

import (
	"context"
	"encoding/binary"
	"fmt"

	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
)

// Per-hop transfer records (cross-shard.md D10–D12). Every shard keeps one
// record per cross-shard message it originated, forwarded or credited, keyed
// by the message identity (origin shard, origin transaction). The records
// live in the chain state: a reorg rolls them back together with balances,
// so a query only ever shows the canonical history, and a second copy of a
// message on one chain makes its block invalid.

// Roles and records are the account query types.
type (
	TransferRole   = query.TransferRole
	TransferRecord = query.TransferRecord
)

const (
	TransferSent      = query.TransferSent
	TransferForwarded = query.TransferForwarded
	TransferCredited  = query.TransferCredited
)

const transferRecordSize = 1 + 4 + 4 + 8 + 8 + 8

func transferKey(origin uint32, tx [shardcap.HashSize]byte) string {
	return "shard/msg/" + string(binary.BigEndian.AppendUint32(nil, origin)) + string(tx[:])
}

func encodeTransferRecord(r TransferRecord) []byte {
	out := []byte{byte(r.Role)}
	out = binary.BigEndian.AppendUint32(out, r.Dst)
	out = binary.BigEndian.AppendUint32(out, r.NextHop)
	out = binary.BigEndian.AppendUint64(out, r.Slot)
	out = binary.BigEndian.AppendUint64(out, r.Height)
	return binary.BigEndian.AppendUint64(out, r.Amount)
}

func decodeTransferRecord(data []byte) (TransferRecord, error) {
	if len(data) != transferRecordSize || data[0] < byte(TransferSent) || data[0] > byte(TransferCredited) {
		return TransferRecord{}, fmt.Errorf("corrupt transfer record")
	}
	return TransferRecord{Role: TransferRole(data[0]), Dst: binary.BigEndian.Uint32(data[1:]), NextHop: binary.BigEndian.Uint32(data[5:]),
		Slot: binary.BigEndian.Uint64(data[9:]), Height: binary.BigEndian.Uint64(data[17:]), Amount: binary.BigEndian.Uint64(data[25:])}, nil
}

// record stores what block b of this shard did with m; a message already
// recorded on this chain is a duplicate and invalidates the block.
func record(ctx context.Context, st store, m shardcap.Envelope, role TransferRole, b *shardcap.Block, amount uint64) error {
	k := transferKey(m.Origin, m.OriginTx)
	if _, ok, err := st.Get(ctx, k); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("message %d/%x already processed on this chain", m.Origin, m.OriginTx[:4])
	}
	r := TransferRecord{Role: role, Dst: m.Dst, Slot: b.Slot, Height: b.Height, Amount: amount}
	if role != TransferCredited {
		r.NextHop = m.NextHop
	}
	return st.Set(ctx, k, encodeTransferRecord(r))
}

// ReadTransfer returns this chain's record of message (origin, tx) in state
// s; false when the chain has not processed it (yet, or on this branch).
func ReadTransfer(ctx context.Context, s core.StateReader, origin uint32, tx [shardcap.HashSize]byte) (TransferRecord, bool, error) {
	data, err := s.Get(ctx, []byte(transferKey(origin, tx)))
	if err == core.ErrNotFound {
		return TransferRecord{}, false, nil
	}
	if err != nil {
		return TransferRecord{}, false, err
	}
	r, err := decodeTransferRecord(data)
	return r, err == nil, err
}

// ReadTransfer implements query.TransferReader.
func (e *Engine) ReadTransfer(ctx context.Context, s core.StateReader, origin uint32, tx [shardcap.HashSize]byte) (TransferRecord, bool, error) {
	return ReadTransfer(ctx, s, origin, tx)
}

// inbound processes the neighbor input of b before any transaction (D11):
// credits add their amount to the recipient on this chain, forwards only
// move through the supply counters (in and out alike, balances untouched).
// Neither touches a nonce or charges a fee, so a fee change on this chain
// cannot hold up a transfer in flight. It returns the amounts received and
// passed on.
func (e *Engine) inbound(ctx context.Context, st store, b *shardcap.Block) (in, out uint64, err error) {
	if b == nil {
		return 0, 0, nil
	}
	amount := func(m shardcap.Envelope) (shardcap.Transfer, error) {
		if m.Kind != shardcap.KindTransfer {
			return shardcap.Transfer{}, fmt.Errorf("inbound message %d/%x of kind %d is not supported", m.Origin, m.OriginTx[:4], m.Kind)
		}
		return shardcap.DecodeTransfer(m.Payload)
	}
	// Platform supply is below 2^63, so no sum can wrap on a valid history;
	// an overflow means corrupt input.
	for _, m := range b.Credits {
		if m.Dst != e.shard.ID {
			return 0, 0, fmt.Errorf("inbound message %d/%x is not for shard %d", m.Origin, m.OriginTx[:4], e.shard.ID)
		}
		t, err := amount(m)
		if err != nil {
			return 0, 0, err
		}
		if err := record(ctx, st, m, TransferCredited, b, t.Amount); err != nil {
			return 0, 0, err
		}
		balance, nonce, err := read(ctx, st, t.To)
		if err != nil {
			return 0, 0, err
		}
		if balance, err = asset.Add(balance, t.Amount); err != nil {
			return 0, 0, fmt.Errorf("inbound credit overflows the recipient balance")
		}
		if in, err = asset.Add(in, t.Amount); err != nil {
			return 0, 0, fmt.Errorf("inbound credits overflow")
		}
		if err := st.Set(ctx, key(t.To), encodeAccount(balance, nonce)); err != nil {
			return 0, 0, err
		}
	}
	for _, m := range b.Forwards {
		if m.Dst == e.shard.ID {
			return 0, 0, fmt.Errorf("message %d/%x for this shard cannot be forwarded", m.Origin, m.OriginTx[:4])
		}
		t, err := amount(m)
		if err != nil {
			return 0, 0, err
		}
		if err := record(ctx, st, m, TransferForwarded, b, t.Amount); err != nil {
			return 0, 0, err
		}
		if in, err = asset.Add(in, t.Amount); err != nil {
			return 0, 0, fmt.Errorf("inbound transfers overflow")
		}
		if out, err = asset.Add(out, t.Amount); err != nil {
			return 0, 0, fmt.Errorf("forwarded transfers overflow")
		}
	}
	return in, out, nil
}

var _ query.TransferReader = (*Engine)(nil)
