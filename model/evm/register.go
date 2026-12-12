package evm

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("model/evm", New)
}
