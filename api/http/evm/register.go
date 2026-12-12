package evm

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/http/evm", New)
}
