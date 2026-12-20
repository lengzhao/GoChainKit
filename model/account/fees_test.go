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
		{"transfer", Transaction{Call: Call{GasLimit: 1}}, 0, 5},
		{"deploy", Transaction{Call: Call{GasLimit: 11}}, 0, 55},
		{"call", Transaction{Call: Call{GasLimit: 11}}, 0, 55},
		{"override", Transaction{Call: Call{GasLimit: 11}}, 2, 22},
		{"native local", Transaction{Call: system.Election.MustCall("Delegate", system.DelegatePayload{})}, 0, 10},
		{"native routed", Transaction{Call: system.Election.MustCall("Delegate", system.DelegatePayload{ToShard: &dst})}, 0, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := FeeRule{GasPrice: u(tc.override)}
			tx := tc.tx
			got, err := MinimumFee(tx, rule, e.contracts.gas.GasPrice)
			if err != nil || got != u(tc.want) {
				t.Fatalf("quote %v, %v", got, err)
			}
			tx.MaxFee = got
			if err := e.checkFee(tx, rule); err != nil {
				t.Fatal(err)
			}
			if tc.want > 0 {
				tx.MaxFee = u(tc.want - 1)
				if e.checkFee(tx, rule) == nil {
					t.Fatal("accepted underpayment")
				}
			}
		})
	}
}

func TestMinimumFeeRejectsInvalidInput(t *testing.T) {
	rule := FeeRule{GasPrice: assetcap.AmountFromParts(2, 0)}
	for _, tx := range []Transaction{
		{Call: Call{}},
		{Call: Call{}},
		{Call: Call{GasLimit: ^uint64(0)}},
		{Call: Call{Contract: system.Election.Address(), Method: "Call", Args: []byte{0xff}}},
	} {
		if _, err := MinimumFee(tx, rule, assetcap.Units(1)); err == nil {
			t.Fatalf("quoted invalid transaction %+v", tx)
		}
	}
}
