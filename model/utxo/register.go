package utxo

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("model/utxo", New)
}
