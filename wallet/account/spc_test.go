package accountwallet

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
)

func TestSPCTransfer(t *testing.T) {
	ctx := t.Context()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	addr, err := SPCAddress(pub)
	if err != nil || addr != sha256.Sum256(pub) {
		t.Fatal(addr, err)
	}
	if _, err := SPCAddress(pub[:64]); err == nil {
		t.Fatal("bad key")
	}
	platform := make([]byte, 32)
	e, err := account.New(account.Config{Network: account.ShardNetwork(platform, 1), Shard: &account.ShardConfig{Platform: platform, ID: 1}, Signatures: gcked.Verifier{}, Allocations: []asset.Allocation{{Address: addr, Amount: asset.Units(100)}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.Protocol().Version, "+spc-localhost-18725-gck18/v2") {
		t.Fatal(e.Protocol())
	}
	chain := core.ID(strings.Repeat("a", 32))
	if err = e.BindChain(chain); err != nil {
		t.Fatal(err)
	}
	p := query.Platform{Shards: []query.PlatformShard{{ID: 1, Chain: hex.EncodeToString([]byte(chain))}}}
	to := asset.Address{9}
	payment, err := PrepareSPC(&p, 1, 1, pub, to, asset.Units(7))
	if err != nil {
		t.Fatal(err)
	}
	origin := "http://localhost:18725"
	display := map[string]any{"rpId": "localhost", "topOrigin": origin, "payeeName": hex.EncodeToString(to[:]), "total": map[string]string{"currency": "GCK", "value": "0.000000000000000007"}, "instrument": map[string]any{"displayName": "C1 · fee " + payment.Fee.Coins() + " GCK", "icon": origin + "/icon.png", "iconMustBeShown": true}}
	raw, err := json.Marshal(map[string]any{"type": "payment.get", "origin": origin, "crossOrigin": false, "challenge": base64.RawURLEncoding.EncodeToString(payment.Challenge), "payment": display})
	if err != nil {
		t.Fatal(err)
	}
	rp := sha256.Sum256([]byte("localhost"))
	auth := append(rp[:], 5, 0, 0, 0, 1)
	sign := func(a, c []byte) []byte {
		h := sha256.Sum256(c)
		digest := sha256.Sum256(append(bytes.Clone(a), h[:]...))
		sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
	sig := sign(auth, raw)
	s, err := payment.Finish(auth, raw, sig)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := DecodeSigned(s)
	if err != nil {
		t.Fatal(err)
	}
	reject := func(name string, v account.Transaction) {
		t.Helper()
		data, err := wirecodec.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = e.DecodeTransaction(data); err == nil {
			t.Error("accepted", name)
		}
	}
	badProof := func(name string, a, c, sig []byte) {
		v := tx
		proof, err := wirecodec.Marshal(account.SPCAssertion{AuthenticatorData: a, ClientDataJSON: c, Signature: sig})
		if err != nil {
			t.Fatal(err)
		}
		v.Signature = proof
		reject(name, v)
	}
	for _, field := range []string{"payment.get", origin, base64.RawURLEncoding.EncodeToString(payment.Challenge), payment.PayeeName, "GCK", `"value":"0.000000000000000007`, "fee ", "icon.png", `"rpId":"localhost`, `"topOrigin":"` + origin} {
		c := bytes.Replace(raw, []byte(field), []byte(field+"x"), 1)
		if !json.Valid(c) || bytes.Equal(raw, c) {
			t.Fatal(field)
		}
		badProof(field, auth, c, sign(auth, c))
	}
	for _, i := range []int{0, 1, 4, 64} {
		a := bytes.Clone(auth)
		if i == 0 {
			a[0] ^= 1
		} else {
			a[32] ^= byte(i)
		}
		badProof("auth", a, raw, sign(a, raw))
	}
	badProof("signature", auth, raw, sig[:len(sig)-1])
	if tx.VerifySPC("other") == nil {
		t.Fatal("wrong chain")
	}
	for name, mutate := range map[string]func(*account.Transaction){
		"nonce":     func(v *account.Transaction) { v.Nonce++ },
		"fee":       func(v *account.Transaction) { v.MaxFee = asset.Units(99) },
		"shard":     func(v *account.Transaction) { v.Shard = account.ShardID(2) },
		"amount":    func(v *account.Transaction) { v.Call = account.TransferCall(to, asset.Units(8)) },
		"recipient": func(v *account.Transaction) { v.Call = account.TransferCall(asset.Address{8}, asset.Units(7)) },
	} {
		v := tx
		mutate(&v)
		reject(name, v)
	}
	data, err := base64.StdEncoding.DecodeString(s.Data)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := e.DecodeTransaction(data)
	if err != nil {
		t.Fatal(err)
	}
	genesis, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.Execute(ctx, modeltest.Reader(genesis), []core.Transaction{accepted})
	if err != nil {
		t.Fatal(err)
	}
	next, err := core.ApplyStateChanges(ctx, genesis, result.Writes, result.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := account.Balance(ctx, modeltest.Reader(next), to); err != nil || got != asset.Units(7) {
		t.Fatal(got, err)
	}
	if _, err = e.CheckAdmission(ctx, modeltest.Reader(next), accepted, nil); err == nil {
		t.Fatal("replay")
	}
}
