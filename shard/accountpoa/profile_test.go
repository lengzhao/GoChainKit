package accountpoa

import (
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/shard"
	"testing"
)

func TestModelFees(t *testing.T) {
	shards := []shard.Shard{{Fees: shard.Fees{CrossTransfer: assetcap.Units(3)}}, {Fees: shard.Fees{Transfer: assetcap.Units(5)}}}
	table := append(ModelFees(&shards[1]), account.FeeRule{From: 100, Transfer: assetcap.Units(7)})
	if table.At(0).Transfer != assetcap.Units(5) || table.At(99).Transfer != assetcap.Units(5) || table.At(100).Transfer != assetcap.Units(7) || ModelFees(&shards[0]).At(1<<40).CrossTransfer != assetcap.Units(3) {
		t.Fatal("fee table lookup")
	}
}
