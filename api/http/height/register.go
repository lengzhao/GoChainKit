package height

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/http/height", New)
}
