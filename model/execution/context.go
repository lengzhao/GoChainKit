package execution

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
)

type Getter interface {
	Get(context.Context, string) ([]byte, bool, error)
}
type Store interface {
	Delete(context.Context, string) error
	Getter
	Set(context.Context, string, []byte) error
}

func Key(address assetcap.Address) string { return "model/account/address/" + string(address[:]) }

// AccountSize is a 16-byte balance followed by an 8-byte nonce.
const AccountSize = assetcap.AmountSize + 8

func EncodeAccount(balance assetcap.Amount, nonce uint64) []byte {
	return binary.BigEndian.AppendUint64(balance.Append(make([]byte, 0, AccountSize)), nonce)
}
func DecodeAccount(data []byte) (assetcap.Amount, uint64, error) {
	if len(data) != AccountSize {
		return assetcap.Amount{}, 0, fmt.Errorf("corrupt account record")
	}
	balance, _ := assetcap.AmountFromBytes(data[:assetcap.AmountSize])
	return balance, binary.BigEndian.Uint64(data[assetcap.AmountSize:]), nil
}
func Read(ctx context.Context, state Getter, address assetcap.Address) (assetcap.Amount, uint64, error) {
	data, ok, err := state.Get(ctx, Key(address))
	if err != nil || !ok {
		return assetcap.Amount{}, 0, err
	}
	return DecodeAccount(data)
}

type Call struct {
	Contract assetcap.Address
	Method   string
	Args     []byte
	GasLimit uint64
}

// Metadata is derived from a signed transaction, never from contract input.
type Metadata struct {
	caller               *assetcap.Address
	Shard                *uint64
	Nonce                uint64
	Allowance            assetcap.Amount
	PublicKey, Signature []byte
}

func (m Metadata) Sender() assetcap.Address {
	if m.caller != nil {
		return *m.caller
	}
	return asset.AddressOf(m.PublicKey)
}

// ChildMetadata deliberately drops the root signature, key, and spending grant.
func ChildMetadata(shard *uint64, caller assetcap.Address) Metadata {
	return Metadata{Shard: shard, caller: &caller}
}

// Context belongs to one invocation. Store is the current block view, not
// the parent snapshot. The VM adapter only exposes its sandboxed host API.
type Context struct {
	// Prepaid is a direct debit already included in this frame’s nonce write.
	Prepaid assetcap.Amount
	Metadata
	Store
	Env      model.ExecutionContext
	Tx       core.Transaction
	Contract assetcap.Address
	Method   string
	GasLimit uint64
	events   []Event
	Block    *shardcap.Block
	Outbound *Sender
}

func (c *Context) Caller() assetcap.Address {
	if c.caller != nil {
		return *c.caller
	}
	if sender, ok := c.Tx.(interface{ Sender() assetcap.Address }); ok {
		return sender.Sender()
	}
	if c.Tx == nil && len(c.PublicKey) == 0 {
		return assetcap.Address{}
	}
	return c.Sender()
}
func (c *Context) Address() assetcap.Address { return c.Contract }
func (c *Context) ShardID() uint64 {
	if c.Shard == nil {
		return 0
	}
	return *c.Shard
}
func (c *Context) TxID() core.ID { return c.Tx.ID() }
func (c *Context) Slot() uint64 {
	if c.Block != nil {
		return c.Block.Slot
	}
	return c.Height()
}
func (c *Context) Height() uint64 {
	if h, ok := c.Env.(interface{ Height() uint64 }); ok {
		return h.Height()
	}
	return 0
}

// Event is buffered per invocation and only included in a successful receipt.
type Event struct {
	Kind string `json:"kind"`
	Data []byte `json:"data"`
}

func (c *Context) Emit(ctx context.Context, event capcontract.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.events = append(c.events, Event{Kind: event.Kind, Data: bytes.Clone(event.Data)})
	return nil
}
func (c *Context) Events() []Event { return c.events }

// Receipt is the canonical receipt of every account transaction.
type Receipt struct {
	Status   string          `json:"status"`
	GasUsed  uint64          `json:"gasUsed"`
	Fee      assetcap.Amount `json:"fee"`
	Refund   assetcap.Amount `json:"refund"`
	Contract string          `json:"contract,omitempty"`
	Output   []byte          `json:"output,omitempty"`
	Events   []Event         `json:"events,omitempty"`
	// Messages are the encoded envelopes a successful call sends, in Seq
	// order.
	Messages [][]byte `json:"messages,omitempty"`
}

func DecodeReceipt(data []byte) (Receipt, error) {
	var r Receipt
	if err := wirecodec.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("invalid receipt: %w", err)
	}
	switch r.Status {
	case "success":
	case "revert", "outOfGas":
		if len(r.Messages) > 0 {
			return r, fmt.Errorf("failed receipt contains messages")
		}
	default:
		return r, fmt.Errorf("invalid receipt status")
	}
	return r, nil
}

type Result struct {
	Receipt        Receipt
	Fee, Out, Burn assetcap.Amount
}
type Contract interface {
	Call(context.Context, *Context, []byte) (Result, error)
}
