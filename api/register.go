package api

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/query", New)
}
