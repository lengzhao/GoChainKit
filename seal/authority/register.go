package authority

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("seal/authority", New)
}
