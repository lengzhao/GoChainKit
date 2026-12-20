package account

import (
	"context"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
)

// Call carries the method separately from its encoded arguments.
type Call struct {
	Contract assetcap.Address
	Method   string
	Args     []byte
	GasLimit uint64
}

// Event is buffered per invocation and only included in a successful receipt.
type Event struct {
	Kind string `json:"kind"`
	Data []byte `json:"data"`
}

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

type CallReader interface {
	QueryCall(context.Context, core.StateReader, model.ExecutionContext, Call) (Receipt, error)
}
