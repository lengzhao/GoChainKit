package keystore

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("keystore/signer", New)
}
