package libp2p

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("network/identity", New)
}
