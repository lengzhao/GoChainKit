package compiler

import "testing"

func TestSimilarNames(t *testing.T) {
	var warnings []string
	warnSimilar([]string{"Bill", "BiIl", "Burn", "Bum", "Transfer"}, func(s string) { warnings = append(warnings, s) })
	if len(warnings) != 2 {
		t.Fatal(warnings)
	}
}
