package composed

import (
	"github.com/lengzhao/GoChainKit/core"
)

type ExecutorConfig struct{}
type ExecutorDeps struct {
	Protocol core.Protocol   `json:"protocol"`
	History  core.ChainStore `json:"history"`
}

func newExecutorPlugin(_ ExecutorConfig, d ExecutorDeps) (core.Executor, error) {
	return NewExecutor(d.Protocol, d.History)
}
