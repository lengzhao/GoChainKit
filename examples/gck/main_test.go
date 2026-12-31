package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	capasset "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	native "github.com/lengzhao/GoChainKit/wallet/account/webauthn"
	"github.com/lengzhao/WalletKit/passkey"
)

// browserPayment is the "payment" member a browser writes into SPC client
// data after showing req (CollectedClientAdditionalPaymentData).
func browserPayment(req *passkey.PaymentRequest, topOrigin string) map[string]any {
	m := map[string]any{
		"rpId": req.RPID, "topOrigin": topOrigin,
		"total":      map[string]any{"currency": req.Total.Currency, "value": req.Total.Value},
		"instrument": map[string]any{"displayName": req.Instrument.DisplayName, "icon": req.Instrument.Icon, "iconMustBeShown": req.Instrument.IconMustBeShown},
	}
	if req.PayeeName != "" {
		m["payeeName"] = req.PayeeName
	}
	if req.PayeeOrigin != "" {
		m["payeeOrigin"] = req.PayeeOrigin
	}
	return m
}

func spcAssert(t *testing.T, a *virtualauthn.Authenticator, req *passkey.PaymentRequest, user []byte, edit func(map[string]any)) []byte {
	t.Helper()
	ch, err := base64.RawURLEncoding.DecodeString(req.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	p := browserPayment(req, a.Origin)
	if edit != nil {
		edit(p)
	}
	return a.Assert("payment.get", ch, user, map[string]any{"payment": p})
}
func TestFlow(t *testing.T) {
	s := newServer()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	call := func(op string, q request) any {
		v, e := s.call(ctx, op, q)
		if e != nil {
			t.Fatalf("%s: %v", op, e)
		}
		return v
	}
	reject := func(op string, q request) {
		if _, e := s.call(ctx, op, q); e == nil {
			t.Fatalf("accepted %s", op)
		}
	}
	a := virtualauthn.New("localhost", origin)
	r := call("register", request{}).(object)
	options := r["options"].(*protocol.CredentialCreation).Response
	if options.RelyingParty.Name != "GCK Explorer" || !strings.HasPrefix(options.User.Name, "GCK ") || options.User.DisplayName != options.User.Name {
		t.Fatal("unexpected registration labels")
	}
	reg := request{ID: r["id"].(string), Credential: a.Create(r["options"].(*protocol.CredentialCreation))}
	first := call("registered", reg).(object)
	reject("registered", reg)
	m := first["meta"].(metadata)
	key := m.Handle
	pub, _ := a.Key.PublicKey.Bytes()
	expected := asset.AddressOf(pub)
	if first["address"] != hex.EncodeToString(expected[:]) {
		t.Fatal("wrong native address")
	}
	s = newServer()
	reject("login", request{Meta: m})
	reject("unlock", request{Meta: m})
	reject("open", request{})
	reject("open", request{Meta: metadata{Handle: m.Handle, ID: m.ID, COSE: []byte("bad")}})
	restored := call("open", request{Meta: m}).(object)
	if restored["address"] != first["address"] {
		t.Fatal("address changed")
	}
	user := request{Token: restored["token"].(string)}
	reject("prepare", request{Token: user.Token, To: "bad", Amount: "1"})
	other := capasset.Address{2}
	recipient := hex.EncodeToString(other[:])
	for _, amount := range []string{"0", "0.0", "-1", "1e2", "1.0000000000000000000", "340282366920938463463.374607431768211456"} {
		if _, err := s.call(ctx, "prepare", request{Token: user.Token, To: recipient, Amount: amount}); err == nil || err.Error() != "invalid amount" {
			t.Fatalf("%s: %v", amount, err)
		}
	}
	s.save("pay/test", pending{expires: time.Now().Add(time.Minute)})
	call("cancel", request{ID: "pay/test"})
	reject("submit", request{ID: "pay/test"})
	if os.Getenv("GCK_LIVE") != "1" {
		return
	}
	p, e := s.gw.Platform(ctx)
	if e != nil {
		t.Fatal(e)
	}
	t.Logf("chain %x", p.ChainID(1))
	fund := call("faucet", user).(gateway.Admission)
	reject("faucet", user)
	if _, e = s.gw.Wait(ctx, fund.ID, 1); e != nil {
		t.Fatal(e)
	}
	dest, _, _ := ed25519.GenerateKey(nil)
	addr := asset.AddressOf(dest)
	prep := func() object {
		return call("prepare", request{Token: user.Token, To: hex.EncodeToString(addr[:]), Amount: "1.2500"}).(object)
	}
	b := prep()
	q := request{ID: b["id"].(string)}
	call("cancel", q)
	reject("submit", q)
	b = prep()
	q = request{ID: b["id"].(string), Credential: spcAssert(t, a, b["payment"].(*passkey.PaymentRequest), key, func(p map[string]any) { p["payeeName"] = "other" })}
	reject("submit", q)
	b = prep()
	q = request{ID: b["id"].(string), Credential: spcAssert(t, a, b["payment"].(*passkey.PaymentRequest), key, nil)}
	tx := call("submit", q).(gateway.Admission)
	reject("submit", q)
	if _, e = s.gw.Wait(ctx, tx.ID, 1); e != nil {
		t.Fatal(e)
	}
	t.Logf("fund %s tx %s receipt %+v", fund.ID, tx.ID, call("receipt", request{ID: tx.ID}))
	from := call("balance", user).(gateway.AccountState)
	to, e := s.gw.Account(ctx, 1, addr)
	if e != nil {
		t.Fatal(e)
	}
	t.Log(from.Balance, from.Nonce, to.Balance)
	if from.Balance.Coins() != "9998.749999999999999999" || to.Balance.Coins() != "1.25" || from.Nonce != 1 {
		t.Fatal("unexpected settlement")
	}
}

func TestNativePayment(t *testing.T) {
	a := virtualauthn.New("localhost", origin)
	pub, _ := a.Key.PublicKey.Bytes()
	platform := query.Platform{ShardCount: 1, Shards: []query.PlatformShard{{ID: 1, Network: "root", Chain: "01"}}}
	pay, e := wallet.PrepareSPC(&platform, 1, 1, pub, capasset.Address{2}, capasset.Units(123))
	if e != nil {
		t.Fatal(e)
	}
	p := pending{meta: metadata{ID: a.ID}, payment: pay}
	r := native.PaymentRequest(pay, a.ID)
	fee := " · fee " + pay.Fee.Coins() + " GCK"
	if r.Total.Currency != "GCK" || r.Total.Value != "0.000000000000000123" || r.Instrument.DisplayName != pay.InstrumentName ||
		!strings.HasSuffix(pay.InstrumentName, fee) {
		t.Fatal("unexpected SPC display", r)
	}
	bad := spcAssert(t, a, r, nil, func(m map[string]any) { m["payeeName"] = "other" })
	if _, e = native.Finish(p.payment, p.meta.ID, bad); e == nil {
		t.Fatal("accepted wrong payee")
	}
	proof := spcAssert(t, a, r, nil, nil)
	signed, e := native.Finish(p.payment, p.meta.ID, proof)
	if e != nil {
		t.Fatal(e)
	}
	tx, e := wallet.DecodeSigned(signed)
	if e != nil || tx.Sender() != asset.AddressOf(pub) || tx.VerifySPC(platform.ChainID(1)) != nil {
		t.Fatal("invalid native transaction", e)
	}
	next, err := wallet.PrepareSPC(&platform, 1, 2, pub, capasset.Address{2}, capasset.Units(123))
	if err != nil {
		t.Fatal(err)
	}
	reconfirmed := pending{meta: p.meta, payment: next}
	if _, err := native.Finish(reconfirmed.payment, reconfirmed.meta.ID, proof); err == nil {
		t.Fatal("accepted previous assertion after nonce change")
	}
	fresh := spcAssert(t, a, native.PaymentRequest(next, a.ID), nil, nil)
	if _, err := native.Finish(reconfirmed.payment, reconfirmed.meta.ID, fresh); err != nil {
		t.Fatal(err)
	}
	p.meta.ID = []byte("wrong")
	if _, e = native.Finish(p.payment, p.meta.ID, proof); e == nil {
		t.Fatal("accepted wrong credential")
	}
}

func TestFaucetGCK(t *testing.T) {
	script := t.TempDir() + "/cli.sh"
	if err := os.WriteFile(script, []byte(`[[ "$*" == "wallet transfer --key account-000 --shard 2 --to recipient --amount-gck 10000" ]] || exit 1
echo '{"admission":{"id":"accepted"}}'
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GCK_SCRIPT", script)
	if _, err := newServer().fund(t.Context(), "recipient", 2); err != nil {
		t.Fatal(err)
	}
}

func TestFaucetCooldown(t *testing.T) {
	t.Setenv("GCK_SCRIPT", "unused")
	s := newServer()
	s.next = time.Now().Add(10 * time.Second)
	s.claims["first"] = time.Now().Add(time.Minute)
	for addr, want := range map[string]faucetCooldown{"first": 60, "second": 10} {
		if _, err := s.fund(t.Context(), addr, 1); err != want {
			t.Fatalf("%s: %v, want %v", addr, err, want)
		}
	}
}
