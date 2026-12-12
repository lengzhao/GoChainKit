package bitcoin

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("transactions/bitcoin", New)
}
