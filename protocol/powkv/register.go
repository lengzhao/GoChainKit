package powkv

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("protocol/powkv", New)
	pluginkit.Register("protocol/powkv/executor", NewPoWKVExecutor)
}
