package keystore

import (
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("signer/ed25519-keystore", New)
}
