package vmpreset_test

import (
	"testing"
	"time"

	"github.com/lengzhao/vm/cap/policy"

	"github.com/lengzhao/GoChainKit/contract/vmpreset"
)

func TestIndependentPolicies(t *testing.T) {
	c := vmpreset.Compiler("build").Plugins
	e := vmpreset.Execution(time.Second, 128, "compiler")
	if c["policy"] == nil || e["policy"] != nil || e["security"] != nil {
		t.Fatal("source policy boundary")
	}
	settings := func(p map[string]any, k string) map[string]any {
		return p[k].(map[string]any)["config"].(map[string]any)
	}
	if settings(c, "policy")["deterministic"] != true || settings(c, "policy")["enableSecurity"] != true {
		t.Fatal("compiler policy")
	}
	if ids := settings(e, "validator")["acceptedPolicies"].([]string); len(ids) != 1 || ids[0] != policy.DeterministicID {
		t.Fatal("missing policy")
	}
	if c["wasm"] != nil || c["validator"] != nil || e["compiler"] != nil || e["builder"] != nil || e["frontend"] != nil {
		t.Fatal("mixed host roles")
	}
	for _, k := range []string{"frontend", "compiler"} {
		if settings(c, k)["requireDeterminism"] != true {
			t.Fatal(k)
		}
	}
	v := settings(e, "validator")
	if v["targetOS"] != "wasip1" || v["targetArch"] != "wasm" || v["requireDeterminism"] != true {
		t.Fatal(v)
	}
}
