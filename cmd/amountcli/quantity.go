// Package amountcli parses and displays amounts for command-line tools.
package amountcli

import (
	"fmt"
	"strings"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
)

// CoinSuffix marks a command-line amount written in whole coins.
const CoinSuffix = "coin"

// ParseQuantity reads a command-line amount with an explicit unit: plain
// digits are smallest units, as before 128-bit amounts ("1250000000000000000"),
// and a "coin" suffix takes up to 18 decimals ("1.25coin"). A decimal point
// without the suffix is refused, so a coin value is never read as units.
func ParseQuantity(s string) (assetcap.Amount, error) {
	if v, ok := strings.CutSuffix(s, CoinSuffix); ok {
		return assetcap.ParseCoins(v)
	}
	if strings.Contains(s, ".") {
		return assetcap.Amount{}, fmt.Errorf("%w: %q has a decimal point; write smallest units or add the %q suffix", assetcap.ErrAmountSyntax, s, CoinSuffix)
	}
	return assetcap.ParseAmount(s)
}

// Flag is a flag.Value amount parsed by ParseQuantity.
type Flag struct{ assetcap.Amount }

func (f *Flag) Set(s string) (err error) {
	f.Amount, err = ParseQuantity(s)
	return err
}

// Display renders a in both units, e.g. "1250000000000000000 (1.25 coin)".
func Display(a assetcap.Amount) string {
	return a.String() + " (" + a.Coins() + " " + CoinSuffix + ")"
}
