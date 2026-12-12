package account

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/account", New)
}
