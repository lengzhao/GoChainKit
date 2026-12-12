package height

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/height", New)
}
