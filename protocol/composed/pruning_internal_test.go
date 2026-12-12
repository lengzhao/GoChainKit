package composed

import "testing"

type promise bool

func (p promise) AllowsSideBranchPruning() bool { return bool(p) }

type pruningRule struct {
	Rule
	promise
}
type pruningChoice struct {
	Choice
	promise
}

func TestPruningPromiseRequiresRuleAndChoice(t *testing.T) {
	for _, c := range []struct {
		rule   Rule
		choice Choice
		want   bool
	}{
		{pruningRule{promise: true}, pruningChoice{promise: true}, true},
		{pruningRule{promise: true}, pruningChoice{promise: false}, false},
		{pruningRule{promise: false}, pruningChoice{promise: true}, false},
		{struct{ Rule }{}, pruningChoice{promise: true}, false},
	} {
		if got := (&Protocol{rule: c.rule, choice: c.choice}).AllowsSideBranchPruning(); got != c.want {
			t.Fatalf("%T/%T: %v", c.rule, c.choice, got)
		}
	}
}
