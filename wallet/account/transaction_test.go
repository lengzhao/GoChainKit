package accountwallet

import (
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
)

func TestQuoteMatchesNativeMinimum(t *testing.T) {
	rule := account.FeeRule{Transfer: assetcap.Units(3), CrossTransfer: assetcap.Units(7)}
	p := query.Platform{Shards: []query.PlatformShard{{ID: 1, Fees: rule}}}
	dst := uint64(2)
	for _, tc := range []struct {
		name string
		args any
		want uint64
	}{
		{"RegisterCandidate", system.CandidatePayload{}, 3}, {"RegisterCandidate", system.CandidatePayload{ToShard: &dst}, 7},
		{"Delegate", system.DelegatePayload{}, 3}, {"Delegate", system.DelegatePayload{ToShard: &dst}, 7},
	} {
		tx := account.Transaction{Kind: account.KindCall, Payload: system.Election.MustCall(tc.name, tc.args)}
		q, err := Quote(&p, 1, tx)
		if err != nil || q != assetcap.Units(tc.want) {
			t.Errorf("%s quote %v, %v; want %d", tc.name, q, err, tc.want)
		}
	}
}
