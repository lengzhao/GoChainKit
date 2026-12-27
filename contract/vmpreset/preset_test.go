package vmpreset_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/contract/vmpreset"
)

func TestIndependentPolicies(t *testing.T) {
	c := vmpreset.Compiler("build").Plugins
	e := vmpreset.Execution(time.Second, 128, "compiler")
	for _, role := range []string{"security", "policy"} {
		if c[role] == nil || !reflect.DeepEqual(c[role], e[role]) {
			t.Fatalf("different %s", role)
		}
	}
	settings := func(p map[string]any, k string) map[string]any {
		return p[k].(map[string]any)["config"].(map[string]any)
	}
	settings(c, "policy")["deterministic"] = false
	if settings(e, "policy")["deterministic"] != true || settings(e, "policy")["enableSecurity"] != true {
		t.Fatal("execution policy changed")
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
