package materializer

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("replication/materializer/local", New)
	pluginkit.Register("replication/materializer/fetch", New)
}
