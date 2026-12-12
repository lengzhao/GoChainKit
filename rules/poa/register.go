package poa

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("rules/poa", New)
}
