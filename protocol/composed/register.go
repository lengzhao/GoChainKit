package composed

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("protocol/composed", NewComposed)
	pluginkit.Register("protocol/composed-pow", NewComposedPoW)
	pluginkit.Register("executor/composed", newExecutorPlugin)
}
