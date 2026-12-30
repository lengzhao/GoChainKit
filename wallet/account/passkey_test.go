package accountwallet_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	gochainkit "github.com/lengzhao/GoChainKit/wallet/account"
	walletkit "github.com/lengzhao/WalletKit"
	"github.com/lengzhao/WalletKit/passkey"

	"github.com/lengzhao/GoChainKit/model/account"
)

const (
	rpID   = "wallet.example.com"
	origin = "https://wallet.example.com"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// Passkey authorization is optional and separate from the chain signature:
// the passkey approves the exact signing envelope (executing chain ID, shard,
// destination, fee, nonce, amount); the GoChainKit keystore key produces the
// signature the node verifies. passkey.Guard lets the keystore sign only that
// envelope, once.
func TestOptionalPasskeyAuthorization(t *testing.T) {
	n, a, signer := setup(t)
	ctx := context.Background()
	c := &clock{time.Unix(1_800_000_000, 0)}
	store := passkey.NewMemStore()
	svc, err := passkey.New(passkey.Config{RPID: rpID, RPDisplayName: "WalletKit", RPOrigins: []string{origin}, Now: c.now}, store)
	if err != nil {
		t.Fatal(err)
	}
	user := []byte("user-1")
	store.PutUser(passkey.User{ID: user, Name: "alice", DisplayName: "Alice"})
	dev := virtualauthn.New(rpID, origin)
	id, opts, err := svc.BeginRegistration(ctx, user, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FinishRegistration(ctx, id, dev.Create(opts)); err != nil {
		t.Fatal(err)
	}
	ad := gochainkit.Adapter{P: n.p}
	approve := func(tx gochainkit.Tx) *passkey.Authorization {
		t.Helper()
		payload, err := ad.SigningBytes(a, tx)
		if err != nil {
			t.Fatal(err)
		}
		intent := passkey.Intent{ChainID: a.ChainID, Account: a.Address, Payload: payload,
			Summary: fmt.Sprintf("Send %d on shard %d, fee %d, nonce %d", tx.Amount, *tx.Shard, tx.Fee, tx.Nonce)}
		u, _ := store.User(ctx, user)
		cid, req, err := svc.BeginAuthorization(ctx, u, intent)
		if err != nil {
			t.Fatal(err)
		}
		auth, err := svc.FinishAuthorization(ctx, cid, intent, dev.Get(req, user))
		if err != nil {
			t.Fatal(err)
		}
		return auth
	}

	tx := transfer(1, 1, 2)
	auth := approve(tx)

	// Tampered after approval: shard, fee or nonce differ from the approved
	// envelope, so the guard refuses before the key is used.
	for name, mod := range map[string]func(*gochainkit.Tx){
		"shard": func(x *gochainkit.Tx) { x.Shard = account.ShardID(2) },
		"fee":   func(x *gochainkit.Tx) { x.Fee = 3 },
		"nonce": func(x *gochainkit.Tx) { x.Nonce = 2 },
	} {
		bad := tx
		mod(&bad)
		if _, err := gochainkit.Sign(ctx, n.p, a, bad, passkey.Guard[[]byte](signer, auth)); !errors.Is(err, walletkit.ErrUnauthorized) {
			t.Fatalf("%s changed after approval: got %v, want ErrUnauthorized", name, err)
		}
	}

	// The approved transaction signs once and the node accepts it.
	signed, err := gochainkit.Sign(ctx, n.p, a, tx, passkey.Guard[[]byte](signer, auth))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.admit(1, rawData(t, signed)); err != nil {
		t.Fatalf("node rejected passkey-approved transaction: %v", err)
	}
	if _, err := gochainkit.Sign(ctx, n.p, a, tx, passkey.Guard[[]byte](signer, auth)); !errors.Is(err, walletkit.ErrUnauthorized) {
		t.Fatalf("second use: got %v, want ErrUnauthorized", err)
	}

	// Expired approval.
	late := approve(transfer(1, 2, 2))
	c.t = c.t.Add(3 * time.Minute)
	if _, err := gochainkit.Sign(ctx, n.p, a, transfer(1, 2, 2), passkey.Guard[[]byte](signer, late)); !errors.Is(err, walletkit.ErrUnauthorized) {
		t.Fatalf("expired: got %v, want ErrUnauthorized", err)
	}

	// Without a passkey the keystore signer is used directly.
	plain, err := gochainkit.Sign(ctx, n.p, a, transfer(1, 3, 2), signer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.admit(1, rawData(t, plain)); err != nil {
		t.Fatal(err)
	}
}
