package keystore

import (
	"github.com/lengzhao/GoChainKit/cap/keystore"
	wk "github.com/lengzhao/WalletKit/keystore"
)

type FileConfig = wk.FileConfig
type EncryptedFile = wk.EncryptedFile

func NewEncryptedFile(c FileConfig, s keystore.SecretSource) (*EncryptedFile, error) {
	return wk.NewEncryptedFile(c, s)
}
