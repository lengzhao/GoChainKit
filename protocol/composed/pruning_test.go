package composed_test

import (
	"testing"

	authority "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	poa "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	pow "github.com/lengzhao/GoChainKit/protocol/composed/pow"
)

// Built-in rules and choices read only the parent chain, so composed protocols
// built from them may evict side branches; see cap/chain.SideBranchPruning.
func TestBuiltInRulesAndChoicesMakePruningPromise(t *testing.T) {
	for name, v := range map[string]any{"pow": &pow.Rules{}, "poa": &poa.Rules{}, "authority": &authority.Choice{}} {
		safe, ok := v.(interface{ AllowsSideBranchPruning() bool })
		if !ok || !safe.AllowsSideBranchPruning() {
			t.Fatalf("%s does not make the promise", name)
		}
	}
}
