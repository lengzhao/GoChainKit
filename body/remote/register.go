package remote

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("body/remote", New)
	pluginkit.Register("body/server", NewServer)
}
