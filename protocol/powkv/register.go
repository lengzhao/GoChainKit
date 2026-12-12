package powkv

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("protocol/powkv", New)
	pluginkit.Register("executor/powkv", NewPoWKVExecutor)
}
