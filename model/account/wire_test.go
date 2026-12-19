package account

import (
	"bytes"
	"encoding/json"
	"testing"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/internal/wirecodec"
	"github.com/lengzhao/GoChainKit/internal/wirecodec/wiretest"
	"github.com/lengzhao/GoChainKit/model/system"
)

func TestWireTransactionPayloads(t *testing.T) {
	for _, tt := range []struct {
		tx   Transaction
		want string
	}{
		{Transaction{Kind: KindDeploy, Shard: ShardID(2), Payload: &DeployPayload{Code: []byte{1}, GasLimit: 1}}, `"Kind":1,"Shard":2`},
		{Transaction{Kind: KindTransfer, Shard: ShardID(2), Payload: &TransferPayload{Amount: asset.Units(9)}}, `"Kind":0,"Shard":2,"Nonce":0,"Fee":"0","Payload":{"To":`},
		{Transaction{Kind: KindCall, Shard: ShardID(1), Payload: system.ShardManager.MustCall("CreateShard", system.CreatePayload{ID: 5, Activation: 100, Burn: asset.Units(11)})}, `"Kind":2,"Shard":1`},
	} {
		raw, err := json.Marshal(tt.tx)
		if err != nil || !bytes.Contains(raw, []byte(tt.want)) {
			t.Fatalf("encode %s %v", raw, err)
		}
		var back Transaction
		if err = json.Unmarshal(raw, &back); err != nil || back.Kind != tt.tx.Kind {
			t.Fatalf("decode %+v %v", back, err)
		}
		again, err := json.Marshal(back)
		if err != nil || !bytes.Equal(raw, again) {
			t.Fatal("unstable payload")
		}
		for _, bad := range [][]byte{
			bytes.Replace(raw, []byte(`"Version":9`), []byte(`"Version":6`), 1),
			bytes.Replace(raw, []byte(`"Payload":{`), []byte(`"Payload":{"Unused":1,`), 1),
			bytes.Replace(raw, []byte(`"Payload":{`), []byte(`"Code":"AQ==","Payload":{`), 1),
		} {
			if json.Unmarshal(bad, &back) == nil {
				t.Fatalf("accepted %s", bad)
			}
		}
	}
}

// Fields belonging to a different payload must not survive wire decoding.
func TestPayloadFieldIsolation(t *testing.T) {
	for _, tt := range []struct {
		tx    Transaction
		extra []string
	}{
		{Transaction{Kind: KindTransfer, Payload: &TransferPayload{Amount: asset.Units(1)}}, []string{"GasLimit", "Shares", "Vote", "Create", "Op"}},
		{Transaction{Kind: KindDeploy, Payload: &DeployPayload{Code: []byte{1}, GasLimit: 1}}, []string{"To", "Input", "ToShard", "Contract"}},
		{Transaction{Kind: KindCall, Payload: &CallPayload{Contract: asset.Address{2}, Input: []byte{1}, GasLimit: 1}}, []string{"Amount", "Code", "ToShard", "DstShard", "Candidate", "Op"}},
	} {
		raw, err := json.Marshal(tt.tx)
		if err != nil {
			t.Fatal(err)
		}
		var decoded Transaction
		if err = json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		body, err := wirecodec.Marshal(tt.tx)
		if err != nil {
			t.Fatal(err)
		}
		if err = wirecodec.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		for _, invalid := range [][]byte{raw, append(bytes.Clone(body), 0), wiretest.Edit(t, body, 8, "Version")} {
			if _, err = decodeBinaryBody(invalid); err == nil {
				t.Fatal("accepted JSON, trailing data or old version")
			}
		}
		for _, field := range tt.extra {
			if _, err = decodeBinaryBody(wiretest.Edit(t, body, 1, "Payload", field)); err == nil {
				t.Fatalf("binary kind %d accepted %s", tt.tx.Kind, field)
			}
			bad := bytes.Replace(raw, []byte(`"Payload":{`), []byte(`"Payload":{"`+field+`":1,`), 1)
			if json.Unmarshal(bad, &decoded) == nil {
				t.Fatalf("kind %d accepted %s", tt.tx.Kind, field)
			}
		}
	}
}

func TestPreparedOwnership(t *testing.T) {
	v := Transaction{Kind: KindCall, Nonce: 1, Shard: ShardID(1), PublicKey: make([]byte, 32), Signature: make([]byte, 64), Payload: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: 2, To: [32]byte{7}, Amount: asset.Units(4)})}
	tx, err := Wrap(v, "chain")
	if err != nil {
		t.Fatal(err)
	}
	p := tx.(*transaction)
	if p.native == nil || p.cost != asset.Units(4) {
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
		copy.Payload.(*CallPayload).Input[0]++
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
	tx := Transaction{Kind: KindTransfer, Nonce: 42, PublicKey: make([]byte, 32), Signature: make([]byte, 64), Payload: &TransferPayload{Amount: asset.Units(1)}}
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
