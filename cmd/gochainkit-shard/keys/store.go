package keys

import (
	"context"
	"path/filepath"

	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	secret "github.com/lengzhao/GoChainKit/keystore/secret"
)

const PasswordEnv = "GOCHAINKIT_KEYSTORE_PASSWORD"

func OpenStore(dir string) (*keystore.EncryptedFile, error) {
	source, e := secret.NewEnvironment(secret.Config{Environment: PasswordEnv}, struct{}{})
	if e != nil {
		return nil, e
	}
	return keystore.NewEncryptedFile(keystore.FileConfig{Directory: filepath.Join(dir, "keys")}, source)
}

func AccountKey(ctx context.Context, dir, name string) ([32]byte, error) {
	store, e := OpenStore(dir)
	if e != nil {
		return [32]byte{}, e
	}
	return suite.CreateAddress(ctx, store, keycap.ID(name))
}
