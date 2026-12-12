package transactions

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("service/transactions", New)
}
