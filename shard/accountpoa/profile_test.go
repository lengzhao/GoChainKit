package accountpoa

import (
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/shard"
)

func TestModelFees(t *testing.T) {
	shards := []shard.Shard{{Fees: shard.Fees{GasPrice: assetcap.Units(3)}}, {Fees: shard.Fees{GasPrice: assetcap.Units(5)}}}
	table := append(ModelFees(&shards[1]), account.FeeRule{From: 100, GasPrice: assetcap.Units(7)})
	if table.At(0).GasPrice != assetcap.Units(5) || table.At(99).GasPrice != assetcap.Units(5) || table.At(100).GasPrice != assetcap.Units(7) || ModelFees(&shards[0]).At(1<<40).GasPrice != assetcap.Units(3) {
		t.Fatal("fee table lookup")
	}
}
