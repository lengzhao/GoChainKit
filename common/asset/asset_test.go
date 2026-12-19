package asset

import (
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
)

// The fee effect is one 16-byte amount; the 8-byte form is refused.
func TestFeeEffect(t *testing.T) {
	big := assetcap.AmountFromParts(3, 4)
	got, err := Fees(model.Transition{Effects: []model.Effect{Fee(big)}})
	if err != nil || got != big {
		t.Fatal(got, err)
	}
	if _, err := Fees(model.Transition{Effects: []model.Effect{{Kind: assetcap.FeeEffect, Data: make([]byte, 8)}}}); err == nil {
		t.Fatal("8-byte fee effect accepted")
	}
}
