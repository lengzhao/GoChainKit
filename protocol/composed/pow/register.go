package pow

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("protocol/composed/pow", New)
}
