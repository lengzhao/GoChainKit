package account

import (
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/model/system"
)

func TestMinimumFeeMatchesAdmission(t *testing.T) {
	u := assetcap.Units
	dst := uint64(2)
	e := Engine{contracts: &contracts{gas: GasSchedule{GasPrice: u(5)}}}
	for _, tc := range []struct {
		name           string
		tx             Transaction
		override, want uint64
	}{
		{"transfer", Transaction{Kind: KindTransfer}, 0, 3},
		{"deploy", Transaction{Kind: KindDeploy, Payload: &DeployPayload{GasLimit: 11}}, 0, 55},
		{"call", Transaction{Kind: KindCall, Payload: &CallPayload{GasLimit: 11}}, 0, 55},
		{"override", Transaction{Kind: KindCall, Payload: &CallPayload{GasLimit: 11}}, 2, 22},
		{"native free", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Stake", system.StakeArgs{})}, 0, 0},
		{"native local", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Delegate", system.DelegatePayload{})}, 0, 3},
		{"native routed", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Delegate", system.DelegatePayload{ToShard: &dst})}, 0, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := FeeRule{Transfer: u(3), CrossTransfer: u(7), GasPrice: u(tc.override)}
			tx := tc.tx
			got, err := MinimumFee(tx, rule, e.contracts.gas.GasPrice)
			if err != nil || got != u(tc.want) {
				t.Fatalf("quote %v, %v", got, err)
			}
			var prepared *system.Invocation
			tx.Fee = got
			if call, ok := tx.Native(); ok {
				prepared = &call
			}
			if err := e.checkFee(tx, prepared, rule); err != nil {
				t.Fatal(err)
			}
			if tc.want > 0 {
				tx.Fee = u(tc.want - 1)
				if call, ok := tx.Native(); ok {
					prepared = &call
				}
				if e.checkFee(tx, prepared, rule) == nil {
					t.Fatal("accepted underpayment")
				}
			}
		})
	}
}

func TestMinimumFeeRejectsInvalidInput(t *testing.T) {
	rule := FeeRule{GasPrice: assetcap.AmountFromParts(2, 0)}
	for _, tx := range []Transaction{
		{Kind: 255},
		{Kind: KindCall, Payload: (*CallPayload)(nil)},
		{Kind: KindDeploy, Payload: &DeployPayload{GasLimit: ^uint64(0)}},
		{Kind: KindCall, Payload: &CallPayload{Contract: system.Election.Address(), Input: []byte{0xff}}},
	} {
		if _, err := MinimumFee(tx, rule, assetcap.Units(1)); err == nil {
			t.Fatalf("quoted invalid transaction %+v", tx)
		}
	}
}
