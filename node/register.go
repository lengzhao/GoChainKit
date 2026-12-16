package node

import (
	"github.com/lengzhao/pluginkit"
)

func newCoordinatorPlugin(_ struct{}, d CoordinatorDeps) (BoundHost, error) { return NewCoordinator(d) }
func init() {
	pluginkit.Register("node/coordinator", newCoordinatorPlugin)
	pluginkit.Register("node/default", NewRunner)
	pluginkit.Register("node/group", NewGroup)
}
