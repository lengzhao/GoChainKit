package utxo

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/http/utxo", New)
}
