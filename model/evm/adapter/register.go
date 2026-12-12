package ethereum

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("model/evm/adapter", New)
}
