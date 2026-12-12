package pow

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("rules/pow", New)
}
