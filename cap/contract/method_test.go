package contract

import "testing"

func TestMethodNames(t *testing.T) {
	for _, s := range []string{"", "transfer", "Transfer1", "Transfer_", "Transfеr", "Transfer\x00", "ABCDEFGHIJKLMNOPQ"} {
		if ValidMethod(s) {
			t.Errorf("accepted %q", s)
		}
	}
	if CheckMethods([]string{"Transfer", "TrAnSfEr"}) == nil {
		t.Fatal("accepted ambiguous names")
	}
	if err := CheckMethods([]string{"A", "ABCDEFGHIJKLMNOP", "BalanceOf"}); err != nil {
		t.Fatal(err)
	}
}
