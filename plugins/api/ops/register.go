package ops

import (
	"github.com/lengzhao/GoChainKit/api/http/ops"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("api/ops", ops.New) }
