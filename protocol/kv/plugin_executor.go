package kv

import (
	"github.com/lengzhao/GoChainKit/core"
)

type KVConfig struct{}
type Deps struct {
	Protocol core.ExecutionProtocol `json:"protocol"`
}

func NewKV(_ KVConfig, d Deps) (core.Executor, error) { return NewExecutor(d.Protocol) }
