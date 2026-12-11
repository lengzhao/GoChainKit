// Package observe registers the in-process metrics registry. One instance is
// shared by reporting components (as their optional observer dependency) and
// by api/ops (as its optional metrics dependency).
package observe

import (
	"github.com/lengzhao/GoChainKit/runtime/metrics"
	"github.com/lengzhao/pluginkit"
)

func New() (*metrics.Registry, error) { return metrics.New(), nil }
func init()                           { pluginkit.Register("observe/metrics", New) }
