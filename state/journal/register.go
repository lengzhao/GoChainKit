package journal

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("state/journal", New)
}
