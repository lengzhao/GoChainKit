package powkv

import (
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/core"
)

type PoWKVExecutorConfig struct{}
type PoWKVExecutorDeps struct {
	Protocol consensuscap.WorkProtocol `json:"protocol"`
	Inner    core.Executor             `json:"inner"`
}

func NewPoWKVExecutor(_ PoWKVExecutorConfig, d PoWKVExecutorDeps) (core.Executor, error) {
	return NewExecutor(d.Protocol, d.Inner)
}
