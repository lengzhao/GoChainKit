package accountwallet

import (
	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/model/account"
	"testing"
)

func TestCrossShardAllowance(t *testing.T) {
	tx := Tx{Kind: KindXTransfer, Shard: account.ShardID(2), DstShard: account.ShardID(1), To: asset.Address{3}, Amount: 30, Fee: 2, Nonce: 1}
	raw, err := tx.Transaction()
	if err != nil || raw.Allowance != asset.Units(tx.Amount) {
		t.Fatalf("allowance %v, err %v", raw.Allowance, err)
	}
	decoded, err := fromWire(raw)
	if err != nil {
		t.Fatal(err)
	}
	again, err := decoded.Transaction()
	if err != nil || again.Allowance != raw.Allowance {
		t.Fatal("round trip changed allowance", err)
	}
	for _, n := range []uint64{0, 29, 31} {
		raw.Allowance = asset.Units(n)
		if _, err := fromWire(raw); err == nil {
			t.Errorf("accepted amount 30 with allowance %d", n)
		}
	}
}
