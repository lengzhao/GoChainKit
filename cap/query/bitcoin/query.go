// Package bitcoin defines optional active-model query contracts.
package bitcoin

import (
	"context"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lengzhao/GoChainKit/core"
)

type BitcoinOutput struct {
	Value      int64  `json:"value,string"`
	Script     []byte `json:"script"`
	Height     int32  `json:"height"`
	MedianTime int64  `json:"medianTime"`
}

type BitcoinReader interface {
	GenesisOutpoints() []wire.OutPoint
	Output(context.Context, core.StateReader, wire.OutPoint) (BitcoinOutput, error)
}
