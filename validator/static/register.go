package static

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("validator/static", New)
}
