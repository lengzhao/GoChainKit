package ops

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/http/ops", New)
}
