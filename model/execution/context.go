package execution

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
)

type Getter interface {
	Get(context.Context, string) ([]byte, bool, error)
}
type Store interface {
	Delete(context.Context, string) error
	Getter
	Set(context.Context, string, []byte) error
}

// FeeRule is one fee table entry, in force from local height From.
type FeeRule struct {
	From uint64 `json:"from"`
	// Transfer and CrossTransfer are the minimum Fee of a local and of a
	// cross-shard transfer; zero means no minimum.
	Transfer      assetcap.Amount `json:"transfer"`
	CrossTransfer assetcap.Amount `json:"crossTransfer"`
	// GasPrice prices contract gas in smallest units per gas; zero keeps the
	// gas schedule's price.
	GasPrice assetcap.Amount `json:"gasPrice"`
}

func Key(address assetcap.Address) string { return "model/account/address/" + string(address[:]) }

// AccountSize is a 16-byte balance followed by an 8-byte nonce.
const AccountSize = assetcap.AmountSize + 8

func EncodeAccount(balance assetcap.Amount, nonce uint64) []byte {
	return binary.BigEndian.AppendUint64(balance.Bytes(), nonce)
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

type TransferPayload struct {
	To     assetcap.Address
	Amount assetcap.Amount
}
type DeployPayload struct {
	Code     []byte
	GasLimit uint64
}
type CallPayload struct {
	Contract assetcap.Address
	Input    []byte
	GasLimit uint64
}

type Payload interface{ payload() }

func (*TransferPayload) payload() {}
func (*DeployPayload) payload()   {}
func (*CallPayload) payload()     {}

// Metadata is derived from a signed transaction, never from contract input.
type Metadata struct {
	Shard                *uint64
	Nonce                uint64
	Fee                  assetcap.Amount
	PublicKey, Signature []byte
}

func (m Metadata) Sender() assetcap.Address { return asset.AddressOf(m.PublicKey) }

// Context belongs to one invocation. Store is the current block view, not
// the parent snapshot. The VM adapter only exposes its sandboxed host API.
type Context struct {
	Metadata
	Store
	Env      model.ExecutionContext
	Tx       core.Transaction
	Contract assetcap.Address
	Deploy   bool
	GasLimit uint64
	events   []Event
	Block    *shardcap.Block
	Outbound *Sender
	Rule     FeeRule
}

func (c *Context) Caller() assetcap.Address  { return c.Sender() }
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
