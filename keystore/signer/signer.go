// Package keystore adapts an exportable local key store to a signer capability.
package keystore

import (
	"bytes"
	"context"
	"fmt"
	store "github.com/lengzhao/GoChainKit/cap/keystore"
	cap "github.com/lengzhao/GoChainKit/cap/signer"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"sync"
)

type Config struct {
	KeyID store.ID `json:"keyID"`
	// Unlocked keeps the private key in process memory after the first
	// successful read, so signing does not pay the store's key derivation
	// (scrypt for keystore/encrypted-file: ~0.2–1 s per read under load).
	// Rotating-authority validators sign inside every own slot and need it;
	// the key is then exposed to anyone who can read process memory, as it is
	// during each signature anyway.
	Unlocked bool `json:"unlocked,omitempty"`
}
type Deps struct {
	Store store.Store `json:"store"`
}

// Signer reads the private key from the store for every signature, so the
// key stays encrypted at rest between uses. The public key is not secret and
// stores never replace a key, so it is derived once and cached: sealers ask
// for it on every scheduling tick, and an encrypted store pays a full KDF
// per read.
type Signer struct {
	store store.Store
	id    store.ID
	mu    sync.Mutex
	pub   *cap.PublicKey

	unlocked bool
	keyMu    sync.Mutex
	key      []byte // cached private key when unlocked
}

func New(c Config, d Deps) (*Signer, error) {
	if d.Store == nil || c.KeyID == "" {
		return nil, fmt.Errorf("signer: store and key ID required")
	}
	return &Signer{store: d.Store, id: c.KeyID, unlocked: c.Unlocked}, nil
}

// storeError intentionally hides store messages which might contain secrets,
// while retaining the original cause and its complete error tree for callers.
type storeError struct{ cause error }

func (e storeError) Error() string { return "signer: key store read failed" }
func (e storeError) Unwrap() error { return e.cause }

// read returns a caller-owned copy of the private key.
func (s *Signer) read(ctx context.Context) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if s.unlocked {
		s.keyMu.Lock()
		defer s.keyMu.Unlock()
		if s.key != nil {
			return bytes.Clone(s.key), nil
		}
	}
	k, e := s.store.Get(ctx, s.id)
	if e != nil {
		clear(k)
		return nil, storeError{cause: e}
	}
	if e = ctx.Err(); e != nil {
		clear(k)
		return nil, e
	}
	if s.unlocked {
		if _, e = suite.PublicKey(k); e != nil {
			clear(k)
			return nil, e
		}
		s.key = bytes.Clone(k)
	}
	return k, nil
}
func (s *Signer) PublicKey(ctx context.Context) (cap.PublicKey, error) {
	if e := ctx.Err(); e != nil {
		return cap.PublicKey{}, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pub != nil {
		return cap.PublicKey{Algorithm: s.pub.Algorithm, Bytes: bytes.Clone(s.pub.Bytes)}, nil
	}
	k, e := s.read(ctx)
	if e != nil {
		return cap.PublicKey{}, e
	}
	defer clear(k)
	p, e := suite.PublicKey(k)
	if e != nil {
		return cap.PublicKey{}, e
	}
	if e = ctx.Err(); e != nil {
		return cap.PublicKey{}, e
	}
	s.pub = &cap.PublicKey{Algorithm: p.Algorithm, Bytes: bytes.Clone(p.Bytes)}
	return p, nil
}
func (s *Signer) Sign(ctx context.Context, d cap.Domain, p []byte) ([]byte, error) {
	k, e := s.read(ctx)
	if e != nil {
		return nil, e
	}
	defer clear(k)
	sig, e := suite.Sign(k, d, p)
	if e != nil {
		return nil, e
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	return sig, nil
}
