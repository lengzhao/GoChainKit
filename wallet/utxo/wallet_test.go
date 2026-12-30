package wallet

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	utxoapi "github.com/lengzhao/GoChainKit/cap/query/utxo"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/model/utxo"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

func TestBuildTransferSelectsMatureCoinsChangeAndFee(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	owner := asset.AddressOf(key[32:])
	to := assetcap.Address{2}
	coins := []utxoapi.UTXOWireCoin{{TransactionID: hex.EncodeToString(make([]byte, 32)), Amount: 100, Spendable: false}, {TransactionID: hex.EncodeToString(append(make([]byte, 31), 1)), Amount: 30, Spendable: true}, {TransactionID: hex.EncodeToString(append(make([]byte, 31), 2)), Amount: 40, Spendable: true}}
	tx, err := BuildTransfer(t.Context(), "dev", signertest.Local(key), to, 50, 3, coins)
	if err != nil {
		t.Fatal(err)
	}
	engine, _ := utxo.New(utxo.Config{Network: "dev"})
	decoded, err := engine.DecodeTransaction(tx.Data)
	if err != nil || tx.ID != hex.EncodeToString([]byte(decoded.ID())) {
		t.Fatal("invalid signed transfer", err)
	}
	raw, err := utxo.Unwrap(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw.Inputs) != 2 || len(raw.Outputs) != 2 || raw.Outputs[0].Amount != 50 || raw.Outputs[1].To != owner || raw.Outputs[1].Amount != 17 {
		t.Fatal(raw)
	}
	for _, amount := range []uint64{0, 100, ^uint64(0)} {
		if _, err = BuildTransfer(t.Context(), "dev", signertest.Local(key), to, amount, 3, coins); err == nil {
			t.Fatal("invalid amount accepted", amount)
		}
	}
	coins[1].TransactionID = "bad"
	if _, err = BuildTransfer(t.Context(), "dev", signertest.Local(key), to, 1, 0, coins); err == nil {
		t.Fatal("bad outpoint accepted")
	}
}

func TestSignEncodedTransactionForOfflineSubmission(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	raw := utxo.Transaction{Network: "offline", Inputs: []utxo.Input{{Previous: utxo.Outpoint{TransactionID: [32]byte{1}}}}, Outputs: []utxo.Output{{To: assetcap.Address{2}, Amount: 3}}}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := SignEncoded(t.Context(), signertest.Local(key), data)
	if err != nil {
		t.Fatal(err)
	}
	engine, _ := utxo.New(utxo.Config{Network: "offline"})
	decoded, err := engine.DecodeTransaction(signed.Data)
	if err != nil || signed.ID != hex.EncodeToString([]byte(decoded.ID())) {
		t.Fatal(signed, err)
	}
	if _, err = SignEncoded(t.Context(), signertest.Local(key), []byte(`{"Network":"offline","unknown":1}`)); err == nil {
		t.Fatal("unknown fields accepted")
	}
	if _, err = SignEncoded(t.Context(), signertest.Local(key), make([]byte, (1<<20)+1)); err == nil {
		t.Fatal("oversized input accepted")
	}
}
