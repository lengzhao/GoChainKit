package account

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/http/account", New)
}
