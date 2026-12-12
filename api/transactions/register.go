package transactions

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/transactions", New)
}
