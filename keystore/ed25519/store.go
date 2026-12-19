package ed25519

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/common/asset"
)

// Generate creates a new store entry without exporting the private key.
func Generate(ctx context.Context, store keycap.Store, id keycap.ID) (signcap.PublicKey, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return signcap.PublicKey{}, err
	}
	defer clear(key)
	if err = store.Create(ctx, id, key); err != nil {
		return signcap.PublicKey{}, err
	}
	return signcap.PublicKey{Algorithm: Algorithm, Bytes: pub}, nil
}

func CreateAddress(ctx context.Context, store keycap.Store, id keycap.ID) (assetcap.Address, error) {
	pub, err := Generate(ctx, store, id)
	if err != nil {
		return assetcap.Address{}, err
	}
	return asset.AddressOf(pub.Bytes), nil
}

// Load validates the stored key. The caller must clear the returned bytes.
func Load(ctx context.Context, store keycap.Store, id keycap.ID) (ed25519.PrivateKey, error) {
	key, err := store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err = PublicKey(key); err != nil {
		clear(key)
		return nil, err
	}
	return ed25519.PrivateKey(key), nil
}
