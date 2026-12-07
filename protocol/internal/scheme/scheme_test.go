package scheme

import "testing"

func TestParse(t *testing.T) {
	for in, want := range map[string]Scheme{"": Flat, FlatName: Flat, TreeName: Tree} {
		if got, err := Parse(in); err != nil || got != want {
			t.Fatal(in, got, err)
		}
	}
	if _, err := Parse("state-tree/v2"); err == nil {
		t.Fatal("unknown scheme accepted")
	}
	if Flat.String() != FlatName || Tree.String() != TreeName {
		t.Fatal("names")
	}
}
