package powkv

import (
	"github.com/lengzhao/GoChainKit/core"
)

type PoWKVExecutorConfig struct{}
type PoWKVExecutorDeps struct {
	Protocol core.ProtocolBound `json:"protocol"`
	Inner    core.Executor      `json:"inner"`
}

func NewPoWKVExecutor(_ PoWKVExecutorConfig, d PoWKVExecutorDeps) (core.Executor, error) {
	return NewExecutor(d.Protocol, d.Inner)
}
