package accountwallet

import (
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
)

func TestQuoteMatchesNativeMinimum(t *testing.T) {
	rule := account.FeeRule{GasPrice: assetcap.Units(3)}
	p := query.Platform{Shards: []query.PlatformShard{{ID: 1, Fees: rule}}}
	dst := uint64(2)
	for _, tc := range []struct {
		name string
		args any
		want uint64
	}{
		{"Register", system.CandidatePayload{}, 12}, {"Register", system.CandidatePayload{ToShard: &dst}, 12},
		{"Delegate", system.DelegatePayload{}, 6}, {"Delegate", system.DelegatePayload{ToShard: &dst}, 6},
	} {
		tx := account.Transaction{Call: system.Election.MustCall(tc.name, tc.args)}
		q, err := Quote(&p, 1, tx)
		if err != nil || q != assetcap.Units(tc.want) {
			t.Errorf("%s quote %v, %v; want %d", tc.name, q, err, tc.want)
		}
	}
}

func TestDynamicQuoteMargin(t *testing.T) {
	u := assetcap.Units
	p := query.Platform{Shards: []query.PlatformShard{{ID: 1, Fees: account.FeeRule{GasPrice: u(9)}, MaxGasPrice: u(100)}}}
	tx := account.Transaction{Call: account.TransferCall(assetcap.Address{1}, u(1))}
	for bound, want := range map[uint64]uint64{0: 9, 10: 10, 100: 12} {
		p.Shards[0].MaxGasPrice = u(bound)
		if got, err := Quote(&p, 1, tx); err != nil || got != u(want) {
			t.Fatal(got, err)
		}
	}
}
