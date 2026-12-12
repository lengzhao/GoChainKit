package router

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("message/router", New)
}
