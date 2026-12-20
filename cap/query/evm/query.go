// Package evm defines optional active-model query contracts.
package evm

import (
	"context"
	"errors"
	"github.com/ethereum/go-ethereum/common"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
)

type EVMAccount struct {
	Balance string            `json:"balance"`
	Nonce   uint64            `json:"nonce,omitempty"`
	Code    []byte            `json:"code,omitempty"`
	Storage map[string]string `json:"storage,omitempty"`
}

type EVMCallRequest struct {
	From  common.Address `json:"from"`
	To    common.Address `json:"to"`
	Data  []byte         `json:"data"`
	Value string         `json:"value,omitempty"`
	Gas   uint64         `json:"gas"`
}

type EVMCallResult struct {
	Data     []byte `json:"data"`
	GasUsed  uint64 `json:"gasUsed"`
	Reverted bool   `json:"reverted"`
}

var ErrEVMCallInput = errors.New("invalid EVM call input")
var ErrEVMCallExecution = errors.New("EVM call execution failed")

type StateReader interface {
	Account(context.Context, core.StateReader, common.Address) (EVMAccount, error)
	Storage(context.Context, core.StateReader, common.Address, common.Hash) (common.Hash, error)
}

type CallReader interface {
	CallInContext(context.Context, core.StateReader, EVMCallRequest, model.ExecutionContext) (EVMCallResult, error)
}

type EVMReader interface {
	StateReader
	CallReader
}
