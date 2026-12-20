// Package utxo defines optional active-model query contracts.
package utxo

import (
	"context"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
)

type UTXOOutpoint struct {
	TransactionID [32]byte
	Index         uint32
}
type UTXOOutput struct {
	To     assetcap.Address
	Amount uint64
}

type Output = UTXOOutput

type UTXOCoin struct {
	Outpoint UTXOOutpoint
	Output
	Coinbase      bool
	CreatedHeight uint64
	MatureHeight  uint64
	Spendable     bool
}

type UTXOBalance struct {
	At         string         `json:"at"`
	Address    string         `json:"address"`
	Height     uint64         `json:"height,string"`
	Spendable  uint64         `json:"spendable,string"`
	Immature   uint64         `json:"immature,string"`
	Coins      []UTXOWireCoin `json:"coins"`
	NextOffset int            `json:"nextOffset"`
}
type UTXOWireCoin struct {
	TransactionID string `json:"transactionId"`
	Index         uint32 `json:"index,string"`
	Amount        uint64 `json:"amount,string"`
	Coinbase      bool   `json:"coinbase"`
	CreatedHeight uint64 `json:"createdHeight,string"`
	MatureHeight  uint64 `json:"matureHeight,string"`
	Spendable     bool   `json:"spendable"`
}

type OutputReader interface {
	Lookup(context.Context, core.StateReader, UTXOOutpoint) (UTXOOutput, error)
}
type CoinReader interface {
	Coins(context.Context, core.StateReader, assetcap.Address, uint64) ([]UTXOCoin, error)
}

type UTXOReader interface {
	OutputReader
	CoinReader
}
