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
	"os"
	"reflect"
	"strings"
	"testing"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/storage/journal"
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
	if !strings.Contains(e.Protocol().Version, "+spc-localhost-18725-gck18/v3") {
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
	display := map[string]any{"rpId": "localhost", "topOrigin": origin, "payeeName": hex.EncodeToString(to[:]), "total": map[string]string{"currency": "GCK", "value": "0.000000000000000007"}, "instrument": map[string]any{"displayName": "GCK · fee " + payment.Fee.Coins() + " GCK", "icon": origin + "/icon.png", "iconMustBeShown": true}}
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

	t.Run("same credential on opted-in child", func(t *testing.T) {
		childChain := core.ID(strings.Repeat("b", 32))
		p.Shards = append(p.Shards, query.PlatformShard{ID: 2, Chain: hex.EncodeToString([]byte(childChain))})
		if _, err := PrepareSPC(&p, 2, 1, pub, to, asset.Units(7)); err == nil {
			t.Fatal("unsigned capability accepted")
		}
		p.SPCTransferShards = []uint64{2}
		child, err := PrepareSPC(&p, 2, 1, pub, to, asset.Units(7))
		if err != nil || !strings.HasPrefix(child.InstrumentName, "GCK S2 · fee ") {
			t.Fatal(err, child.InstrumentName)
		}
		client := bytes.Replace(raw, []byte(base64.RawURLEncoding.EncodeToString(payment.Challenge)), []byte(base64.RawURLEncoding.EncodeToString(child.Challenge)), 1)
		if _, err := child.Finish(auth, client, sign(auth, client)); err == nil {
			t.Fatal("accepted root display")
		}
		client = bytes.Replace(client, []byte(payment.InstrumentName), []byte(child.InstrumentName), 1)
		signed, err := child.Finish(auth, client, sign(auth, client))
		if err != nil || signed.Shard != 2 {
			t.Fatal(err, signed.Shard)
		}
		encoded, err := base64.StdEncoding.DecodeString(signed.Data)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.DecodeTransaction(encoded); err == nil {
			t.Fatal("child transaction accepted on root")
		}
		for _, enabled := range []bool{false, true} {
			engine, err := account.New(account.Config{Network: account.ShardNetwork(platform, 2), Shard: &account.ShardConfig{Platform: platform, ID: 2}, SPCTransfers: enabled, Signatures: gcked.Verifier{}, Allocations: []asset.Allocation{{Address: addr, Amount: asset.Units(100)}}})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(engine.Protocol().Version, "+spc-transfer-") != enabled {
				t.Fatal(engine.Protocol())
			}
			if err = engine.BindChain(childChain); err != nil {
				t.Fatal(err)
			}
			accepted, err := engine.DecodeTransaction(encoded)
			if !enabled {
				if err == nil {
					t.Fatal("disabled child accepted transfer")
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			initial, err := engine.Genesis(ctx)
			if err != nil {
				t.Fatal(err)
			}
			result, err := engine.Execute(ctx, modeltest.Reader(initial), []core.Transaction{accepted})
			if err != nil {
				t.Fatal(err)
			}
			final, err := core.ApplyStateChanges(ctx, initial, result.Writes, result.Deletes)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := account.Balance(ctx, modeltest.Reader(final), to); err != nil || got != asset.Units(7) {
				t.Fatal(got, err)
			}
			if _, err = engine.CheckAdmission(ctx, modeltest.Reader(final), accepted, nil); err == nil {
				t.Fatal("replay")
			}
		}
	})
	// Same credential, sequential transfer and call in one block. The missing
	// target reverts, retaining only fees and nonce.
	rt, err := contract.Open(ctx, contract.Config{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop(ctx)
	j, err := journal.New(journal.Config{})
	if err != nil {
		t.Fatal(err)
	}
	enabled, err := account.New(account.Config{Network: account.ShardNetwork(platform, 1), Shard: &account.ShardConfig{Platform: platform, ID: 1}, Signatures: gcked.Verifier{}, SPCContracts: true, Contracts: &account.ContractConfig{Runtime: rt, Journals: j}, Allocations: []asset.Allocation{{Address: addr, Amount: asset.Units(10000000)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = enabled.BindChain(chain); err != nil {
		t.Fatal(err)
	}
	input := account.Transaction{Shard: account.ShardID(1), Nonce: 2, PublicKey: bytes.Clone(pub), Allowance: asset.Units(42), Call: account.Call{Contract: asset.Address{8}, Method: "Charge", Args: []byte{128}, GasLimit: 1000000}}
	cp, err := PrepareSPCTransaction(&p, input)
	if err != nil {
		t.Fatal(err)
	}
	want := input.Clone()
	want.MaxFee = cp.Fee
	for _, x := range []account.Transaction{input, cp.Transaction()} {
		*x.Shard = 9
		x.PublicKey[1] ^= 1
		x.Args[0] ^= 1
	}
	if !reflect.DeepEqual(cp.Transaction(), want) {
		t.Fatal("aliased preview")
	}
	display["payeeName"] = cp.PayeeName
	display["total"] = map[string]string{"currency": "GCK", "value": cp.Value}
	display["instrument"].(map[string]any)["displayName"] = cp.InstrumentName
	client, err := json.Marshal(map[string]any{"type": "payment.get", "origin": origin, "crossOrigin": false, "challenge": base64.RawURLEncoding.EncodeToString(cp.Challenge), "payment": display})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{cp.PayeeName, cp.InstrumentName, cp.Value, cp.Currency, cp.InstrumentIcon} {
		changed := bytes.Replace(client, []byte(field), []byte(field+"x"), 1)
		if _, err := cp.Finish(auth, changed, sign(auth, changed)); err == nil {
			t.Error(field)
		}
	}
	cs, err := cp.Finish(auth, client, sign(auth, client))
	if err != nil || cs.Kind != "call" {
		t.Fatal(cs, err)
	}
	ct, err := DecodeSigned(cs)
	if err != nil {
		t.Fatal(err)
	}
	ct.Signature = nil
	if !reflect.DeepEqual(ct, want) {
		t.Fatal("finish changed transaction")
	}
	cb, err := base64.StdEncoding.DecodeString(cs.Data)
	if err != nil {
		t.Fatal(err)
	}
	call, err := enabled.DecodeTransaction(cb)
	if err != nil {
		t.Fatal(err)
	}
	transfer, err := enabled.DecodeTransaction(data)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := enabled.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = enabled.Execute(ctx, modeltest.Reader(initial), []core.Transaction{call, transfer}); err == nil {
		t.Fatal("nonce gap")
	}
	mixed, err := enabled.Execute(ctx, modeltest.Reader(initial), []core.Transaction{transfer, call})
	if err != nil {
		t.Fatal(err)
	}
	final, err := core.ApplyStateChanges(ctx, initial, mixed.Writes, mixed.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	payer, err := account.ReadAccount(ctx, modeltest.Reader(final), addr)
	if err != nil || len(mixed.Receipts) != 2 {
		t.Fatal(err)
	}
	receipt, err := account.DecodeReceipt(mixed.Receipts[1].Data)
	if err != nil || receipt.Status != account.StatusRevert || cp.Fee.Less(receipt.Fee) {
		t.Fatal(receipt, err)
	}
	restored, err := payer.Balance.Add(receipt.Fee)
	if err != nil {
		t.Fatal(err)
	}
	restored, err = restored.Add(payment.Fee)
	if err != nil || payer.Nonce != 2 || restored != asset.Units(9999993) {
		t.Fatal(payer, err)
	}
}

func TestSPCContractFinishVectors(t *testing.T) {
	raw, err := os.ReadFile("../../model/account/testdata/spc.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors map[string]struct {
		Chain           string
		Payload, Signed []byte
	}
	if err = json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"CALL", "PUBLISH", "DEPLOY"} {
		t.Run(op, func(t *testing.T) {
			v := vectors[op]
			var tx, signed account.Transaction
			if err := wirecodec.Unmarshal(v.Payload, &tx); err != nil {
				t.Fatal(err)
			}
			if err := wirecodec.Unmarshal(v.Signed, &signed); err != nil {
				t.Fatal(err)
			}
			var proof account.SPCAssertion
			if err := wirecodec.Unmarshal(signed.Signature, &proof); err != nil {
				t.Fatal(err)
			}
			platform := query.Platform{Shards: []query.PlatformShard{{ID: 1, Chain: hex.EncodeToString([]byte(v.Chain))}}}
			if _, err := PrepareSPCTransaction(&platform, signed); err == nil {
				t.Fatal("already signed")
			}
			tx.MaxFee = asset.Amount{}
			payment, err := PrepareSPCTransaction(&platform, tx)
			if err != nil {
				t.Fatal(err)
			}
			platform.Shards[0].Chain = ""
			tx.Args[0] ^= 1
			if _, err := payment.Finish(nil, nil, nil); err == nil {
				t.Fatal("empty proof")
			}
			out, err := payment.Finish(proof.AuthenticatorData, proof.ClientDataJSON, proof.Signature)
			if err != nil || out.Data != base64.StdEncoding.EncodeToString(v.Signed) || out.Kind != strings.ToLower(op) || out.Operation != out.Kind {
				t.Fatal(out, err)
			}
		})
	}
}
