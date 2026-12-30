package account

import (
	"bytes"
	"encoding/json"
	"testing"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/tests/wiretest"
)

func TestWireCalls(t *testing.T) {
	for _, c := range []Call{DeployCall([]byte{1}, 1), TransferCall(asset.Address{}, asset.Units(9)), system.ShardManager.MustCall("CreateShard", system.CreatePayload{ID: 5})} {
		tx := Transaction{Shard: ShardID(1), Call: c}
		raw, err := json.Marshal(tx)
		if err != nil {
			t.Fatal(err)
		}
		var back Transaction
		if err = json.Unmarshal(raw, &back); err != nil || back.Method != c.Method {
			t.Fatalf("%s %v", raw, err)
		}
		body, err := wirecodec.Marshal(tx)
		if err != nil {
			t.Fatal(err)
		}
		if err = wirecodec.Unmarshal(body, &back); err != nil || back.Method != c.Method {
			t.Fatal(err)
		}
		for _, invalid := range [][]byte{raw, append(bytes.Clone(body), 0), wiretest.Edit(t, body, 9, "Version"), wiretest.Edit(t, body, 1, "Kind")} {
			if _, err = decodeBinaryBody(invalid); err == nil {
				t.Fatal("accepted malformed or legacy transaction")
			}
		}
		for _, field := range []string{"Kind", "Payload", "Fee", "Value"} {
			bad := bytes.Replace(raw, []byte("{"), []byte(`{"`+field+`":1,`), 1)
			if json.Unmarshal(bad, &back) == nil {
				t.Fatalf("accepted %s", field)
			}
		}
	}
}
func TestPreparedOwnership(t *testing.T) {
	v := Transaction{Nonce: 1, Shard: ShardID(1), PublicKey: make([]byte, 32), Signature: make([]byte, 64), Call: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: 2, To: [32]byte{7}, Amount: asset.Units(4)})}
	tx, err := Wrap(v, "chain")
	if err != nil {
		t.Fatal(err)
	}
	p := tx.(*transaction)
	if p.native == nil || p.native.Amount() != asset.Units(4) {
		t.Fatal("missing prepared call")
	}
	orig := bytes.Clone(p.encoded)
	returned, err := Unwrap(tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, copy := range []Transaction{v, returned} {
		copy.PublicKey[0]++
		copy.Signature[0]++
		*copy.Shard = 9
		copy.Args[0]++
	}
	raw, err := new(Engine).EncodeTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	raw[0]++
	actual, _ := wirecodec.Marshal(p.value)
	if !bytes.Equal(orig, p.encoded) || !bytes.Equal(orig, actual) {
		t.Fatal("prepared transaction escaped")
	}
}

func mustReceipt(t *testing.T, raw []byte) Receipt {
	t.Helper()
	r, err := DecodeReceipt(raw)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDecodedTransactionOwnsCanonicalBytes(t *testing.T) {
	tx := Transaction{Nonce: 42, PublicKey: make([]byte, 32), Signature: make([]byte, 64), Call: TransferCall([32]byte{}, asset.Units(1))}
	raw, err := wirecodec.Marshal(tx)
	if err != nil {
		t.Fatal(err)
	}
	original := bytes.Clone(raw)
	v, err := decodeBinaryBody(raw)
	if err != nil {
		t.Fatal(err)
	}
	p, err := prepare(v, "chain", raw)
	if err != nil {
		t.Fatal(err)
	}
	clear(raw)
	again, err := wirecodec.Marshal(p.value)
	if err != nil || !bytes.Equal(p.encoded, original) || !bytes.Equal(again, original) {
		t.Fatalf("input buffer retained: %v", err)
	}
	wrapped, err := Wrap(tx, "chain")
	if err != nil || wrapped.ID() != p.ID() {
		t.Fatal("transaction identity changed", err)
	}
	long := bytes.Replace(original, []byte("Nonce\x18\x2a"), []byte("Nonce\x19\x00\x2a"), 1)
	if bytes.Equal(long, original) {
		t.Fatal("missing nonce")
	}
	var out Transaction
	if wirecodec.Unmarshal(long, &out) == nil {
		t.Fatal("accepted noncanonical nonce")
	}
}

func TestLocalTransferDetails(t *testing.T) {
	to, amount := asset.Address{42}, asset.Units(17)
	tx := Transaction{Call: TransferCall(to, amount)}
	got, err := tx.LocalTransfer()
	if err != nil || got.To != to || got.Amount != amount {
		t.Fatalf("local transfer %+v: %v", got, err)
	}
	if quoted, err := tx.TransferAmount(); err != nil || quoted != got.Amount {
		t.Fatalf("amount %v: %v", quoted, err)
	}
	tx.Args = tx.Args[:len(tx.Args)-1]
	if _, err := tx.LocalTransfer(); err == nil {
		t.Fatal("accepted truncated arguments")
	}
	tx.Call = system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: 2, To: to, Amount: amount})
	if _, err := tx.LocalTransfer(); err == nil {
		t.Fatal("accepted a cross-shard transfer as local")
	}
}
