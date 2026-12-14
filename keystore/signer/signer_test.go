package keystore_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	store "github.com/lengzhao/GoChainKit/cap/keystore"
	cap "github.com/lengzhao/GoChainKit/cap/signer"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	custody "github.com/lengzhao/GoChainKit/keystore/signer"
	"strings"
	"testing"
)

type fake struct {
	k, last []byte
	err     error
	calls   int
}

func (f *fake) Get(context.Context, store.ID) ([]byte, error) {
	f.calls++
	f.last = bytes.Clone(f.k)
	return f.last, f.err
}
func (*fake) Create(context.Context, store.ID, []byte) error { panic("unexpected create") }
func (*fake) Delete(context.Context, store.ID) error         { panic("unexpected delete") }
func TestCustody(t *testing.T) {
	ctx := context.Background()
	f := &fake{k: ed25519.NewKeyFromSeed(make([]byte, 32))}
	s, e := custody.New(custody.Config{KeyID: store.ID(strings.Repeat("x", 200))}, custody.Deps{Store: f})
	if e != nil || f.calls != 0 {
		t.Fatal(e, f.calls)
	}
	pub, e := s.PublicKey(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(f.last, make([]byte, len(f.last))) {
		t.Fatal("private not cleared")
	}
	d := cap.Domain{Chain: "c", Purpose: "p", Version: "1"}
	sig, e := s.Sign(ctx, d, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = (suite.Verifier{}).Verify(ctx, pub, d, nil, sig); e != nil {
		t.Fatal(e)
	}
	pub.Bytes[0] ^= 1
	reads := f.calls
	p2, e := s.PublicKey(ctx)
	if e != nil || bytes.Equal(pub.Bytes, p2.Bytes) {
		t.Fatal("public alias", e)
	}
	if f.calls != reads {
		t.Fatal("public key not cached: store read again")
	}
	fault := errors.New("SECRET")
	f.err = errors.Join(context.Canceled, fault)
	_, e = s.Sign(ctx, d, nil)
	if !errors.Is(e, fault) || !errors.Is(e, context.Canceled) || strings.Contains(e.Error(), "SECRET") {
		t.Fatal(e)
	}
	if !bytes.Equal(f.last, make([]byte, len(f.last))) {
		t.Fatal("failure not cleared")
	}
	f.err = nil
	f.k[63] ^= 1
	fresh, e := custody.New(custody.Config{KeyID: "fresh"}, custody.Deps{Store: f})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = fresh.PublicKey(ctx); e == nil {
		t.Fatal("malformed accepted")
	}
	if !bytes.Equal(f.last, make([]byte, len(f.last))) {
		t.Fatal("invalid key not cleared")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	before := f.calls
	if _, e = s.PublicKey(cancelled); !errors.Is(e, context.Canceled) || f.calls != before {
		t.Fatal("cancel", e)
	}
}

func TestUnlockedReadsStoreOnce(t *testing.T) {
	ctx := context.Background()
	f := &fake{k: ed25519.NewKeyFromSeed(make([]byte, 32))}
	s, e := custody.New(custody.Config{KeyID: "k", Unlocked: true}, custody.Deps{Store: f})
	if e != nil {
		t.Fatal(e)
	}
	d := cap.Domain{Chain: "c", Purpose: "p", Version: "1"}
	pub, e := s.PublicKey(ctx)
	if e != nil {
		t.Fatal(e)
	}
	for range 3 {
		sig, e := s.Sign(ctx, d, []byte("m"))
		if e != nil {
			t.Fatal(e)
		}
		if e = (suite.Verifier{}).Verify(ctx, pub, d, []byte("m"), sig); e != nil {
			t.Fatal(e)
		}
	}
	if f.calls != 1 {
		t.Fatalf("store read %d times, want 1", f.calls)
	}
	// A malformed key is never cached.
	bad := &fake{k: make([]byte, 3)}
	s, _ = custody.New(custody.Config{KeyID: "k", Unlocked: true}, custody.Deps{Store: bad})
	for range 2 {
		if _, e = s.Sign(ctx, d, nil); e == nil {
			t.Fatal("malformed key accepted")
		}
	}
	if bad.calls != 2 {
		t.Fatal("malformed key cached")
	}
}
