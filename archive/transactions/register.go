package transactions

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("archive/transactions", New)
}
