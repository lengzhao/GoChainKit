package ethereum

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("transactions/ethereum", New)
}
