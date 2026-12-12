package keystore

import (
	cap "github.com/lengzhao/GoChainKit/cap/keystore"
	"github.com/lengzhao/pluginkit"
)

type Deps struct {
	Secret cap.SecretSource `json:"secret"`
}

func newEncryptedFilePlugin(c FileConfig, d Deps) (*EncryptedFile, error) {
	return NewEncryptedFile(c, d.Secret)
}
func newMemoryPlugin() (*Memory, error) { return NewMemory(), nil }
func init() {
	pluginkit.Register("keystore/encrypted-file", newEncryptedFilePlugin)
	pluginkit.Register("keystore/memory", newMemoryPlugin)
}
