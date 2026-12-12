package http

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/http", New)
	pluginkit.Register("api/http/admin", NewAdmin)
}
