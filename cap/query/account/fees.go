package account

import (
	"context"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
)

// FeeView quotes the next block on top of At. AppliedPrice is the price
// charged in the anchor block, including on a period boundary.
type FeeView struct {
	At               string        `json:"at"`
	Shard            uint64        `json:"shard"`
	Height           uint64        `json:"height,string"`
	From             uint64        `json:"from"`
	Fees             asset.FeeRule `json:"fees"`
	Dynamic          bool          `json:"dynamic"`
	BaseGasPrice     asset.Amount  `json:"baseGasPrice"`
	AppliedPrice     asset.Amount  `json:"appliedPrice"`
	MinGasPrice      asset.Amount  `json:"minGasPrice"`
	MaxGasPrice      asset.Amount  `json:"maxGasPrice"`
	BlockGasLimit    uint64        `json:"blockGasLimit,string"`
	MaxTransactions  uint64        `json:"maxTransactions"`
	GasUsed          uint64        `json:"gasUsed,string"`
	Transactions     uint64        `json:"transactions"`
	Target           uint64        `json:"targetUtilizationBps"`
	Load             uint64        `json:"currentUtilizationBps"`
	AdjustmentBlocks uint64        `json:"adjustmentBlocks"`
	NextAdjustment   uint64        `json:"nextAdjustmentHeight,string"`
	History          []FeeChange   `json:"history,omitempty"`
}
type FeeChange struct {
	From  uint64       `json:"from,string"`
	Price asset.Amount `json:"gasPrice"`
	Load  uint64       `json:"averageUtilizationBps"`
}
type FeeReader interface {
	ReadFees(context.Context, core.StateReader) (FeeView, error)
}
