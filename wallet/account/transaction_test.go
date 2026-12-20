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
