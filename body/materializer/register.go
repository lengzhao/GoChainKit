package materializer

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("body/local", New)
	pluginkit.Register("body/fetch", New)
}
