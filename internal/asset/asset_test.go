package asset

import (
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
)

// Command-line amounts name their unit: digits are smallest units (as
// before), a "coin" suffix is whole coins; a bare decimal point is refused
// so "1.5" is never silently read as either.
func TestParseQuantity(t *testing.T) {
	for in, want := range map[string]string{
		"1000":                     "1000",
		"0":                        "0",
		"1coin":                    "1000000000000000000",
		"1.25coin":                 "1250000000000000000",
		"0.000000000000000001coin": "1",
		"340282366920938463463374607431768211455": "340282366920938463463374607431768211455",
	} {
		a, err := ParseQuantity(in)
		if err != nil || a.String() != want {
			t.Fatalf("%s: %s %v", in, a, err)
		}
	}
	for _, in := range []string{"1.5", "1.25 coin", "coin", "-1", "1e18", "01", "1coins", "340282366920938463463374607431768211456", "0.0000000000000000001coin"} {
		if _, err := ParseQuantity(in); err == nil {
			t.Fatalf("parsed %q", in)
		}
	}
	if got := Display(assetcap.Units(1_250_000_000_000_000_000)); got != "1250000000000000000 (1.25 coin)" {
		t.Fatal(got)
	}
}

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
	if _, err := Uint64(assetcap.AmountFromParts(1, 0)); err == nil {
		t.Fatal("2^64 narrowed")
	}
}
