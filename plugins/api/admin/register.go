package admin

import (
	apihttp "github.com/lengzhao/GoChainKit/api/http"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("api/admin", apihttp.NewAdmin) }
