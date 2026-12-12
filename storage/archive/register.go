package transactions

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("storage/archive", New)
}
