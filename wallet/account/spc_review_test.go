package accountwallet_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	gochainkit "github.com/lengzhao/GoChainKit/wallet/account"
	gckpass "github.com/lengzhao/GoChainKit/wallet/account/passkey"
	walletkit "github.com/lengzhao/WalletKit"
	"github.com/lengzhao/WalletKit/passkey"
)

var display = gckpass.Display{Unit: "GCK", Icon: origin + "/spc-icon.png"}

// spcAssert answers req as a browser that showed exactly req.
func spcAssert(t *testing.T, dev *virtualauthn.Authenticator, req *passkey.PaymentRequest, user []byte, edit func(map[string]any)) []byte {
	t.Helper()
	ch, err := base64.RawURLEncoding.DecodeString(req.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	p := map[string]any{
		"rpId": req.RPID, "topOrigin": dev.Origin, "payeeName": req.PayeeName,
		"total":      map[string]any{"currency": req.Total.Currency, "value": req.Total.Value},
		"instrument": map[string]any{"displayName": req.Instrument.DisplayName, "icon": req.Instrument.Icon, "iconMustBeShown": true},
	}
	if edit != nil {
		edit(p)
	}
	return dev.Assert("payment.get", ch, user, map[string]any{"payment": p})
}

// An account v1 cross-shard transfer approved in the browser's native SPC
// dialog: the dialog shows the full recipient address, the amount and unit,
// and shards, fee and nonce; the approval lets the GoChainKit keystore sign
// that exact envelope once, and the node accepts it.
func TestSPCApprovesAccountV3Transfer(t *testing.T) {
	n, a, signer := setup(t)
	ctx := context.Background()
	store := passkey.NewMemStore()
	svc, err := passkey.New(passkey.Config{RPID: rpID, RPDisplayName: "WalletKit", RPOrigins: []string{origin}}, store)
	if err != nil {
		t.Fatal(err)
	}
	user := []byte("user-1")
	store.PutUser(passkey.User{ID: user, Name: "alice", DisplayName: "Alice"})
	dev := virtualauthn.New(rpID, origin)
	id, opts, err := svc.BeginPaymentRegistration(ctx, user, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FinishRegistration(ctx, id, dev.Create(opts)); err != nil {
		t.Fatal(err)
	}
	ad := gochainkit.Adapter{P: n.p}
	tx := gochainkit.Tx{Kind: gochainkit.KindXTransfer, Shard: account.ShardID(2), DstShard: account.ShardID(1), Nonce: 1, To: bob(), Amount: 50, Fee: 3}

	intent, err := gckpass.PaymentIntent(ad, a, tx, display)
	if err != nil {
		t.Fatal(err)
	}
	d := intent.Payment
	if d.PayeeName != func() string { b := bob(); return hex.EncodeToString(b[:]) }() || len(d.PayeeName) != 64 || d.Value != "50" || d.Currency != "GCK" ||
		d.InstrumentName != "GoChainKit shard 2 → shard 1 · fee 3 GCK · nonce 1" {
		t.Fatalf("display: %+v", d)
	}
	user1, _ := store.User(ctx, user)
	approve := func(edit func(map[string]any)) (*passkey.Authorization, error) {
		cid, req, err := svc.BeginPaymentConfirmation(ctx, user1, intent)
		if err != nil {
			t.Fatal(err)
		}
		return svc.FinishAuthorization(ctx, cid, intent, spcAssert(t, dev, req, user, edit))
	}

	// The dialog showed a different recipient or amount than the envelope.
	for name, edit := range map[string]func(map[string]any){
		"payee":  func(m map[string]any) { m["payeeName"] = strings.Repeat("0", 64) },
		"amount": func(m map[string]any) { m["total"] = map[string]any{"currency": "GCK", "value": "5"} },
		"shards": func(m map[string]any) {
			m["instrument"] = map[string]any{"displayName": "GoChainKit shard 2 → shard 2 · fee 3 GCK · nonce 1", "icon": display.Icon}
		},
	} {
		if _, err := approve(edit); !errors.Is(err, walletkit.ErrUnauthorized) {
			t.Fatalf("display %s changed: got %v", name, err)
		}
	}

	auth, err := approve(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !auth.SPC {
		t.Fatal("not an SPC approval")
	}
	// Changed after approval: the guard refuses before the key is used.
	for name, mod := range map[string]func(*gochainkit.Tx){
		"recipient":  func(x *gochainkit.Tx) { x.To[0] ^= 1 },
		"amount":     func(x *gochainkit.Tx) { x.Amount = 5000 },
		"same-shard": func(x *gochainkit.Tx) { x.Kind, x.DstShard = gochainkit.KindTransfer, nil },
		"fee":        func(x *gochainkit.Tx) { x.Fee = 30 },
	} {
		bad := tx
		mod(&bad)
		if _, err := gochainkit.Sign(ctx, n.p, a, bad, passkey.Guard[[]byte](signer, auth)); !errors.Is(err, walletkit.ErrUnauthorized) {
			t.Fatalf("%s changed after approval: got %v", name, err)
		}
	}
	signed, err := gochainkit.Sign(ctx, n.p, a, tx, passkey.Guard[[]byte](signer, auth))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.admit(2, rawData(t, signed)); err != nil {
		t.Fatalf("node rejected SPC-approved transaction: %v", err)
	}
	if _, err := gochainkit.Sign(ctx, n.p, a, tx, passkey.Guard[[]byte](signer, auth)); !errors.Is(err, walletkit.ErrUnauthorized) {
		t.Fatalf("second use: %v", err)
	}

	// Contract calls cannot be shown as a payment.
	call := gochainkit.Tx{Kind: gochainkit.KindCall, Shard: account.ShardID(2), Nonce: 2, To: bob(), GasLimit: 10, Fee: 10}
	if _, err := gckpass.PaymentIntent(ad, a, call, display); err == nil {
		t.Fatal("contract call accepted for SPC display")
	}
}

// distinct is a recipient whose 64 hex characters do not repeat, so a
// truncated payee line cannot be mistaken for the full address.
const distinct = "3f9c2a7e5b1d48c06e2f917a4bd3c5e80a6f1b2c9d7e43a5f0816c2e9b4d7a51"

// The instrument line can repeat the recipient's tail for dialogs that
// truncate the payee line; the payee line and the signature keep the full
// address, so an address that only shares the tail is still refused.
func TestSPCPayeeTailAndAmounts(t *testing.T) {
	n, a, signer := setup(t)
	ctx := context.Background()
	ad := gochainkit.Adapter{P: n.p}
	to, err := gochainkit.ParseAddress(distinct)
	if err != nil {
		t.Fatal(err)
	}
	tx := gochainkit.Tx{Kind: gochainkit.KindXTransfer, Shard: account.ShardID(2), DstShard: account.ShardID(1), Nonce: 4, To: to, Amount: 1 << 53, Fee: 3}
	tail := display
	tail.PayeeTail = 8
	intent, err := gckpass.PaymentIntent(ad, a, tx, tail)
	if err != nil {
		t.Fatal(err)
	}
	if d := intent.Payment; d.PayeeName != distinct || d.InstrumentName != "to …9b4d7a51 · GoChainKit shard 2 → shard 1 · fee 3 GCK · nonce 4" {
		t.Fatalf("display with tail: %+v", d)
	}
	for _, bad := range []int{-1, 65} {
		tail.PayeeTail = bad
		if _, err := gckpass.PaymentIntent(ad, a, tx, tail); err == nil {
			t.Fatalf("payee tail %d accepted", bad)
		}
	}
	tail.PayeeTail = 64
	if full, err := gckpass.PaymentIntent(ad, a, tx, tail); err != nil || !strings.HasPrefix(full.Payment.InstrumentName, "to …"+distinct+" · ") {
		t.Fatalf("payee tail 64: %v %+v", err, full.Payment)
	}

	// Amounts around 2^53 are shown exactly, as base-unit integers.
	for _, amt := range []uint64{1<<53 - 1, 1 << 53, 1<<53 + 1, 1<<64 - 1 - 3} { // the largest amount that leaves room for the fee
		x := tx
		x.Amount = amt
		in, err := gckpass.PaymentIntent(ad, a, x, display)
		if err != nil {
			t.Fatal(err)
		}
		if want := strconv.FormatUint(amt, 10); in.Payment.Value != want || !strings.Contains(in.Summary, "Send "+want+" GCK") {
			t.Fatalf("amount %d shown as %q / %q", amt, in.Payment.Value, in.Summary)
		}
	}

	// Approve the tailed display, then try to sign for an address that
	// shares the 8-character tail: the guard refuses it.
	store := passkey.NewMemStore()
	svc, err := passkey.New(passkey.Config{RPID: rpID, RPDisplayName: "WalletKit", RPOrigins: []string{origin}}, store)
	if err != nil {
		t.Fatal(err)
	}
	user := []byte("user-1")
	store.PutUser(passkey.User{ID: user, Name: "alice", DisplayName: "Alice"})
	dev := virtualauthn.New(rpID, origin)
	id, opts, err := svc.BeginPaymentRegistration(ctx, user, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FinishRegistration(ctx, id, dev.Create(opts)); err != nil {
		t.Fatal(err)
	}
	u, _ := store.User(ctx, user)
	cid, req, err := svc.BeginPaymentConfirmation(ctx, u, intent)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := svc.FinishAuthorization(ctx, cid, intent, spcAssert(t, dev, req, user, nil))
	if err != nil {
		t.Fatal(err)
	}
	lookalike := tx
	copy(lookalike.To[:], bytes.Repeat([]byte{0xee}, 28)) // same last 4 bytes = same 8 hex tail
	if hex.EncodeToString(lookalike.To[:])[56:] != distinct[56:] {
		t.Fatal("lookalike does not share the tail")
	}
	if _, err := gochainkit.Sign(ctx, n.p, a, lookalike, passkey.Guard[[]byte](signer, auth)); !errors.Is(err, walletkit.ErrUnauthorized) {
		t.Fatalf("tail-only lookalike signed: %v", err)
	}
	if _, err := gochainkit.Sign(ctx, n.p, a, tx, passkey.Guard[[]byte](signer, auth)); err != nil {
		t.Fatal(err)
	}
}
