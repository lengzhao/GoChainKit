package composed

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("protocol/composed", NewComposed)
	pluginkit.Register("protocol/composed/pow-protocol", NewComposedPoW)
	pluginkit.Register("protocol/composed/executor", newExecutorPlugin)
}
