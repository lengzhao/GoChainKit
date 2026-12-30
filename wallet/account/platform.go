package accountwallet

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
)

// ChainPrefix prefixes the WalletKit chain ID of a GoChainKit platform.
const ChainPrefix = "gochainkit:"

// Platform is what a wallet needs to sign for every shard of a platform.
type Platform query.Platform

// Shard is one chain of the platform.
type Shard = query.PlatformShard

// PublicationConfig resolves the executing shard's supported source profile.
func (p *Platform) PublicationConfig(id uint64) (account.SourceConfig, error) {
	s, err := p.entry(id)
	if err != nil {
		return account.SourceConfig{}, err
	}
	return account.PublicationConfig(s.Publication)
}

// ChainID is the WalletKit chain ID of the platform.
func (p *Platform) ChainID() string { return ChainPrefix + p.Platform }

// Check validates the platform description.
func (p *Platform) Check() error {
	if p == nil || p.Platform == "" || len(p.Shards) == 0 {
		return errors.New("gochainkit: empty platform")
	}
	for i, s := range p.Shards {
		if s.ID == 0 || i > 0 && s.ID <= p.Shards[i-1].ID || s.Network == "" {
			return fmt.Errorf("gochainkit: shard %d incomplete", i)
		}
		if c, err := hex.DecodeString(s.Chain); err != nil || len(c) == 0 {
			return fmt.Errorf("gochainkit: shard %d chain ID missing", i)
		}
	}
	return nil
}

func (p *Platform) shard(v *uint64, field string) (uint64, error) {
	if v == nil {
		return 0, fmt.Errorf("gochainkit: %s required: every transaction names its chain explicitly", field)
	}
	if _, err := p.entry(*v); err == nil {
		return *v, nil
	}
	return 0, fmt.Errorf("gochainkit: %s %d not in platform", field, *v)
}
func (p *Platform) entry(id uint64) (Shard, error) {
	if p == nil || id == 0 {
		return Shard{}, errors.New("invalid platform or zero shard")
	}
	if x, ok := (*query.Platform)(p).Shard(id); ok {
		return *x, nil
	}
	return Shard{}, fmt.Errorf("shard %d not in platform", id)
}
func (p *Platform) Chain(s uint64) (core.ID, error) {
	x, err := p.entry(s)
	if err != nil {
		return "", err
	}
	c, err := hex.DecodeString(x.Chain)
	if err != nil || len(c) == 0 {
		return "", fmt.Errorf("gochainkit: shard %d chain ID missing", s)
	}
	return core.ID(c), nil
}

// Quote is the default signing cap for the executing shard.
func (p *Platform) Quote(t Tx) (uint64, error) { return p.quote(t, true) }
func (p *Platform) quote(t Tx, margin bool) (uint64, error) {
	if t.Shard == nil {
		return 0, errors.New("Shard required")
	}
	if p == nil || *t.Shard == 0 {
		return 0, errors.New("invalid platform or zero shard")
	}
	v, err := t.Transaction()
	if err != nil {
		return 0, err
	}
	var cost assetcap.Amount
	if margin {
		cost, err = Quote((*query.Platform)(p), *t.Shard, v)
	} else {
		sh, e := p.entry(*t.Shard)
		if e != nil {
			return 0, e
		}
		cost, err = account.MinimumFee(v, sh.Fees, account.DefaultGasSchedule.GasPrice)
	}
	if err != nil {
		return 0, err
	}
	n, ok := cost.Uint64()
	if !ok {
		return 0, errors.New("fee exceeds uint64")
	}
	return n, nil
}

// NewAccount returns the platform account of an account public key.
func (p *Platform) NewAccount(key ed25519.PublicKey) (Account, error) {
	if len(key) != ed25519.PublicKeySize {
		return Account{}, errors.New("gochainkit: account keys are 32-byte Ed25519 keys")
	}
	return Account{ChainID: p.ChainID(), Address: Address(key), Key: bytes.Clone(key)}, nil
}

// Address is the hex account address of key (sha256 of the key), the same on
// every shard.
func Address(key ed25519.PublicKey) string {
	a := account.Transaction{PublicKey: key}.Sender()
	return hex.EncodeToString(a[:])
}

// ParseAddress decodes a hex account address.
func ParseAddress(s string) (assetcap.Address, error) {
	var a assetcap.Address
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(a) {
		return a, fmt.Errorf("gochainkit: address must be %d hex bytes", len(a))
	}
	copy(a[:], b)
	return a, nil
}
