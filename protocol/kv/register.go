package kv

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("protocol/kv", New)
	pluginkit.Register("protocol/kv/executor", NewKV)
}
