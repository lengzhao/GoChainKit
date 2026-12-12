package kv

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("protocol/kv", New)
	pluginkit.Register("executor/kv", NewKV)
}
