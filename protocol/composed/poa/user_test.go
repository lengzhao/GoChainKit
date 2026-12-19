package poa

import (
	"crypto/ed25519"
	"crypto/sha256"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/internal/asset"
)

type user struct {
	key   ed25519.PrivateKey
	addr  assetcap.Address
	home  uint64
	nonce uint64
}

// xsUser is a key funded on shard home; accounts are per chain, so home is
// only where this test gives it a balance.
func xsUser(home uint64, tag byte) *user {
	seed := sha256.Sum256([]byte{tag})
	key := ed25519.NewKeyFromSeed(seed[:])
	return &user{key: key, addr: asset.AddressOf(key.Public().(ed25519.PublicKey)), home: home}
}
