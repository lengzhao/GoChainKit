package ed25519

import (
	"context"
	"crypto/ed25519"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/common/asset"
	wk "github.com/lengzhao/WalletKit/keystore/ed25519"
)

func Generate(ctx context.Context, store keycap.Store, id keycap.ID) (signcap.PublicKey, error) {
	return wk.Generate(ctx, store, id)
}
func Load(ctx context.Context, store keycap.Store, id keycap.ID) (ed25519.PrivateKey, error) {
	return wk.Load(ctx, store, id)
}
func CreateAddress(ctx context.Context, store keycap.Store, id keycap.ID) (assetcap.Address, error) {
	pub, err := Generate(ctx, store, id)
	if err != nil {
		return assetcap.Address{}, err
	}
	return asset.AddressOf(pub.Bytes), nil
}
