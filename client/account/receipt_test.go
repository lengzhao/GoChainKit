package accountclient

import (
	"testing"

	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/account"
)

func TestDecodeReceipt(t *testing.T) {
	data, err := wirecodec.Marshal(account.Receipt{Status: account.StatusSuccess, GasUsed: 7})
	if err != nil {
		t.Fatal(err)
	}
	raw := gateway.RawReceipt{ID: "tx", BlockID: "block", Shard: 3, Index: 4, Data: data}
	got, err := DecodeReceipt(raw)
	if err != nil || got.ID != raw.ID || got.BlockID != raw.BlockID || got.Shard != raw.Shard || got.Index != raw.Index || got.GasUsed != 7 || got.Status != account.StatusSuccess {
		t.Fatalf("receipt %+v, error %v", got, err)
	}
	raw.Data = []byte{0xff}
	if _, err := DecodeReceipt(raw); err == nil {
		t.Fatal("accepted invalid receipt")
	}
}
