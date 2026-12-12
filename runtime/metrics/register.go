package metrics

import (
	"github.com/lengzhao/pluginkit"
)

func newRegistryPlugin() (*Registry, error) { return New(), nil }
func init() {
	pluginkit.Register("observe/metrics", newRegistryPlugin)
}
