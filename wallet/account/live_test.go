package accountwallet_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/keystore"
	"github.com/lengzhao/GoChainKit/keystore/secret"
	kssigner "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	gochainkit "github.com/lengzhao/GoChainKit/wallet/account"
	gckgw "github.com/lengzhao/GoChainKit/wallet/account/gateway"
	gckks "github.com/lengzhao/GoChainKit/wallet/account/keystore"
	walletkit "github.com/lengzhao/WalletKit"
	"github.com/lengzhao/WalletKit/passkey"
)

// TestLiveNetwork drives a running GoChainKit sharded network (see
// scripts/gochainkit-e2e.sh): explicit-shard transfers signed with the
// encrypted GoChainKit keystore, node-side verification on submission,
// receipts and balances, tampered submissions rejected by the nodes, and a
// passkey-approved transfer. Skipped unless WALLETKIT_GCK_GATEWAY is set.
//
//	WALLETKIT_GCK_GATEWAY   gateway URL, e.g. http://127.0.0.1:47999
//	WALLETKIT_GCK_KEYSTORE  encrypted keystore directory holding a funded key
//	WALLETKIT_GCK_KEY       key ID (default account-000)
//	GOCHAINKIT_KEYSTORE_PASSWORD  keystore passphrase
func TestLiveNetwork(t *testing.T) {
	base := os.Getenv("WALLETKIT_GCK_GATEWAY")
	if base == "" {
		t.Skip("WALLETKIT_GCK_GATEWAY not set; run scripts/gochainkit-e2e.sh")
	}
	keyID := os.Getenv("WALLETKIT_GCK_KEY")
	if keyID == "" {
		keyID = "account-000"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	gw := &gckgw.Gateway{Base: base}
	p, err := gw.Platform(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Shards) < 2 {
		t.Fatalf("need at least 2 shards, platform has %d", len(p.Shards))
	}
	src, err := secret.NewEnvironment(secret.Config{Environment: "GOCHAINKIT_KEYSTORE_PASSWORD"}, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	store, err := keystore.NewEncryptedFile(keystore.FileConfig{Directory: os.Getenv("WALLETKIT_GCK_KEYSTORE")}, src)
	if err != nil {
		t.Fatal(err)
	}
	ks, err := kssigner.New(kssigner.Config{KeyID: keycap.ID(keyID)}, kssigner.Deps{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	a, err := gckks.Account(ctx, p, ks)
	if err != nil {
		t.Fatal(err)
	}
	signer := gckks.Signer{S: ks}
	addr, _ := gochainkit.ParseAddress(a.Address)
	to := bob()
	record(t, "platform", map[string]any{"platform": p.Platform, "shards": p.Shards, "account": a.Address})

	state := func(s uint64, who [32]byte) gckgw.AccountState {
		t.Helper()
		st, err := gw.Account(ctx, s, who)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	// send signs tx (Shard set, nonce = current + 1, fee = executing chain's
	// quote), first submits tampered copies that the node must reject, then
	// the original, waits for the receipt and checks balances and nonces on
	// every shard.
	send := func(name string, tx gochainkit.Tx, sign walletkit.Signer[[]byte]) gochainkit.Signed {
		t.Helper()
		s := *tx.Shard
		before := make(map[uint64]gckgw.AccountState)
		for _, sh := range p.Shards {
			i := sh.ID
			before[i] = state(uint64(i), addr)
		}
		tx.Nonce = before[s].Nonce + 1
		if tx.Fee, err = p.Quote(tx); err != nil {
			t.Fatal(err)
		}
		signed, err := gochainkit.Sign(ctx, p, a, tx, sign)
		if err != nil {
			t.Fatalf("%s: sign: %v", name, err)
		}
		other := 3 - s
		for field, v := range map[string]any{"Shard": other, "Fee": tx.Fee + 1, "Nonce": tx.Nonce + 1, "Amount": tx.Amount + 1} {
			forged := tamper(t, signed, field, v)
			_, err := gw.Submit(ctx, forged)
			var api *gckgw.APIError
			if !errors.As(err, &api) || api.Status/100 != 4 {
				t.Fatalf("%s: tampered %s: node answered %v, want 4xx", name, field, err)
			}
			record(t, name+": tampered "+field+" rejected", map[string]any{"status": api.Status, "code": api.Code})
		}
		adm, err := gw.Submit(ctx, signed)
		if err != nil {
			t.Fatalf("%s: submit: %v", name, err)
		}
		r, err := gw.Wait(ctx, signed)
		if err != nil {
			t.Fatalf("%s: receipt: %v", name, err)
		}
		after := make(map[uint64]gckgw.AccountState)
		for _, sh := range p.Shards {
			i := sh.ID
			after[i] = state(uint64(i), addr)
		}
		for _, sh := range p.Shards {
			i := sh.ID
			wantBal, wantNonce := before[i].Balance, before[i].Nonce
			if uint64(i) == s {
				wantBal, wantNonce = wantBal-tx.Amount-tx.Fee, wantNonce+1
			}
			if after[i].Balance != wantBal || after[i].Nonce != wantNonce {
				t.Fatalf("%s: shard %d balance/nonce %d/%d, want %d/%d", name, i, after[i].Balance, after[i].Nonce, wantBal, wantNonce)
			}
		}
		record(t, name, map[string]any{"id": signed.ID, "shard": s, "dstShard": tx.DstShard, "nonce": tx.Nonce, "fee": tx.Fee, "amount": tx.Amount,
			"admission": adm.Status, "receipt": r, "balanceBefore": before[s].Balance, "balanceAfter": after[s].Balance, "nonceAfter": after[s].Nonce})
		return signed
	}

	// 1. Transfer on shard 1, keystore signer, no passkey.
	first := send("transfer shard 1", gochainkit.Tx{Kind: gochainkit.KindTransfer, Shard: account.ShardID(1), To: to, Amount: 100}, signer)

	// Resubmitting the confirmed transaction does not execute it again.
	if adm, err := gw.Submit(ctx, first); err == nil && adm.Status != "confirmed" {
		t.Fatalf("resubmission admitted as %q", adm.Status)
	}
	if st := state(1, addr); st.Nonce != mustDecode(t, first).Nonce {
		t.Fatalf("resubmission changed nonce to %d", st.Nonce)
	}
	record(t, "resubmission not re-executed", map[string]any{"id": first.ID})

	// 2. Passkey-approved transfer on shard 2.
	c := &clock{time.Now()}
	ps := passkey.NewMemStore()
	svc, err := passkey.New(passkey.Config{RPID: rpID, RPDisplayName: "WalletKit", RPOrigins: []string{origin}, Now: c.now}, ps)
	if err != nil {
		t.Fatal(err)
	}
	user := []byte("live-user")
	ps.PutUser(passkey.User{ID: user, Name: "alice", DisplayName: "Alice"})
	dev := virtualauthn.New(rpID, origin)
	rid, ropts, err := svc.BeginRegistration(ctx, user, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FinishRegistration(ctx, rid, dev.Create(ropts)); err != nil {
		t.Fatal(err)
	}
	tx := gochainkit.Tx{Kind: gochainkit.KindTransfer, Shard: account.ShardID(2), To: to, Amount: 70}
	tx.Nonce = state(2, addr).Nonce + 1
	if tx.Fee, err = p.Quote(tx); err != nil {
		t.Fatal(err)
	}
	payload, err := gochainkit.Adapter{P: p}.SigningBytes(a, tx)
	if err != nil {
		t.Fatal(err)
	}
	intent := passkey.Intent{ChainID: a.ChainID, Account: a.Address, Payload: payload, Summary: fmt.Sprintf("Send %d on shard 2, fee %d", tx.Amount, tx.Fee)}
	u, _ := ps.User(ctx, user)
	cid, copts, err := svc.BeginAuthorization(ctx, u, intent)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := svc.FinishAuthorization(ctx, cid, intent, dev.Get(copts, user))
	if err != nil {
		t.Fatal(err)
	}
	moved := tx
	moved.Shard = account.ShardID(1)
	moved.Fee, _ = p.Quote(moved) // valid on shard 1, but not what the passkey approved
	if _, err := gochainkit.Sign(ctx, p, a, moved, passkey.Guard[[]byte](signer, auth)); !errors.Is(err, walletkit.ErrUnauthorized) {
		t.Fatalf("passkey approval reused for another shard: %v", err)
	}
	record(t, "passkey approval refused for shard 1", nil)
	send("passkey-approved transfer shard 2", tx, passkey.Guard[[]byte](signer, auth))
	if _, err := gochainkit.Sign(ctx, p, a, tx, passkey.Guard[[]byte](signer, auth)); !errors.Is(err, walletkit.ErrUnauthorized) {
		t.Fatalf("passkey approval used twice: %v", err)
	}
	record(t, "passkey approval single use", nil)

	// 3. Source inclusion alone does not establish destination credit.
	cross := send("cross-shard 2->1", gochainkit.Tx{Kind: gochainkit.KindXTransfer, Shard: account.ShardID(2), DstShard: account.ShardID(1), To: to, Amount: 30}, signer)
	tr, err := gw.Track(ctx, cross.Shard, cross.ID, "arrived", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	record(t, "cross-shard tracking", tr)
	if !tr.Reached {
		t.Fatalf("no arrival: %+v", tr)
	}
	view, err := gw.TransferOf(ctx, p, cross)
	if err != nil {
		t.Fatal(err)
	}
	if view.Stage() != "arrived" && view.Stage() != "final" {
		t.Fatalf("credit no longer verified: %+v", view)
	}
	record(t, "cross-shard credit", view)
}

func tamper(t *testing.T, s gochainkit.Signed, field string, v any) gochainkit.Signed {
	t.Helper()
	tx, err := s.Decode()
	if err != nil {
		t.Fatal(err)
	}
	n, _ := v.(uint64)
	if i, ok := v.(int); ok {
		n = uint64(i)
	}
	switch field {
	case "Fee":
		tx.Fee = n
	case "Amount":
		tx.Amount = n
	case "Shard":
		// Change the envelope after construction so a two-shard route
		// is checked by the node, not rejected by the wallet builder.
	case "DstShard":
		tx.DstShard = &n
		if v == nil {
			tx.DstShard = nil
			tx.Kind = gochainkit.KindTransfer
		}
	case "Nonce":
		tx.Nonce = n
	default:
		t.Fatal(field)
	}
	raw, err := tx.Transaction()
	if err != nil {
		t.Fatal(err)
	}
	if field == "Shard" {
		raw.Shard = &n
		if v == nil {
			raw.Shard = nil
		}
	}
	data, err := wirecodec.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	s.Data = base64.StdEncoding.EncodeToString(data)
	return s
}

func mustDecode(t *testing.T, s gochainkit.Signed) gochainkit.Tx {
	t.Helper()
	tx, err := s.Decode()
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

// record logs one evidence line as JSON.
func record(t *testing.T, step string, v any) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"step": step, "data": v})
	t.Logf("EVIDENCE %s", b)
}
