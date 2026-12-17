package account

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"sync/atomic"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
)

type countingVerifier struct {
	gcked.Verifier
	calls atomic.Int64
}

func (v *countingVerifier) Verify(ctx context.Context, key signcap.PublicKey, d signcap.Domain, payload, sig []byte) error {
	v.calls.Add(1)
	return v.Verifier.Verify(ctx, key, d, payload, sig)
}

// A transaction is checked on pool entry, by the builder and by every
// importer; only the first successful check verifies the signature.
func TestVerifiedSignaturesAreCached(t *testing.T) {
	v := &countingVerifier{}
	e := bound(t, Config{Network: "sigcache", Signatures: v})
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	tx := signed(t, e, key, Transaction{Nonce: 1, To: assetcap.Address{1}, Amount: assetcap.Units(1)})
	for range 3 {
		if err := e.ValidateTransaction(context.Background(), tx); err != nil {
			t.Fatal(err)
		}
	}
	data, err := e.EncodeTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.DecodeTransaction(data); err != nil {
		t.Fatal(err)
	}
	if n := v.calls.Load(); n != 1 {
		t.Fatalf("verifications = %d, want 1", n)
	}

	// A forged signature is never cached: it fails every time.
	raw, _ := Unwrap(tx)
	raw.Signature = append([]byte(nil), raw.Signature...)
	raw.Signature[0] ^= 1
	forged, err := Wrap(raw, e.Chain())
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if e.ValidateTransaction(context.Background(), forged) == nil {
			t.Fatal("forged signature accepted")
		}
	}
	if n := v.calls.Load(); n != 3 {
		t.Fatalf("verifications = %d, want 3", n)
	}

	// The cache is per chain binding: the same bytes under another chain
	// are verified (and fail) under that chain's domain.
	other := bound(t, Config{Network: "sigcache-other", Signatures: v})
	if other.ValidateTransaction(context.Background(), tx) == nil {
		t.Fatal("transaction accepted on another chain")
	}
}

func TestSigCacheEvictsOldest(t *testing.T) {
	c := newSigCache()
	first := [32]byte{1}
	c.add(first)
	for i := range sigCacheSize {
		c.add([32]byte{2, byte(i), byte(i >> 8), byte(i >> 16)})
	}
	if c.has(first) {
		t.Fatal("oldest entry not evicted")
	}
	if len(c.set) != sigCacheSize {
		t.Fatalf("size %d, want %d", len(c.set), sigCacheSize)
	}
}
