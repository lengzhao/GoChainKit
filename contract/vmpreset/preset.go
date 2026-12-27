// Package vmpreset selects the chain's deterministic WASI profiles. It registers
// no plugins: the offline compiler and the executing node link different hosts.
package vmpreset

import (
	"time"

	"github.com/lengzhao/vm/assembly"
)

func options() assembly.Options {
	return assembly.Options{RequireDeterminism: true, EnableSecurityChecks: true}
}

// Compiler retains the VM frontend and builder, targeting deterministic WASI.
func Compiler(dir string) assembly.Config {
	o := options()
	o.ContractStorageDir = dir
	cfg := assembly.CompilerConfig(o)
	cfg.Plugins["compiler"].(map[string]any)["use"] = "compiler/wasip1"
	return cfg
}

// Execution provides the VM services used by the chain's journal-backed kernel.
// The host adds its own binding, runner wrapper and typed bindings.
func Execution(timeout time.Duration, memoryMB int, engine string) map[string]any {
	p := assembly.PolicyPlugins(options())
	p["meters"] = map[string]any{"use": "gas/meters"}
	p["validator"] = map[string]any{
		"use":    "policy/artifact",
		"config": map[string]any{"targetOS": "wasip1", "targetArch": "wasm", "requireDeterminism": true},
		"deps":   map[string]any{"policy": "policy"},
	}
	p["wasm"] = map[string]any{
		"use":    "runner/wazero",
		"config": map[string]any{"timeout": timeout.String(), "memoryMB": memoryMB, "engine": engine},
	}
	return p
}
