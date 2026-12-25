package composed

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("protocol/composed", NewComposed)
	pluginkit.Register("protocol/composed/genesis", offlineGenesis)
	pluginkit.Register("protocol/composed/executor", newExecutorPlugin)
}
