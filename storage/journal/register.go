package journal

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("storage/journal", New)
}
