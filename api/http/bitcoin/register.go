package bitcoin

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("api/native-bitcoin", New)
}
