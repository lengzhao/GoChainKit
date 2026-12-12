package router

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("network/router", New)
}
