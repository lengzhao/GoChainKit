package height

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("query/height", New)
}
