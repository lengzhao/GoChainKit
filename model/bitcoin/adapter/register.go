package bitcoin

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("model/bitcoin/adapter", New)
}
