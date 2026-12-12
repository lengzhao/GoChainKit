package remote

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("replication/body/remote", New)
	pluginkit.Register("replication/body/server", NewServer)
}
