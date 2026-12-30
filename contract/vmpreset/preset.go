// Package vmpreset selects the chain's deterministic WASI profiles. It registers
// no plugins: the offline compiler and the executing node link different hosts.
package vmpreset

import (
	"time"

	"github.com/lengzhao/vm/cap/builder"

	"github.com/lengzhao/vm/assembly"
)

func options() assembly.Options {
	return assembly.Options{Target: builder.Target{OS: "wasip1", Arch: "wasm"}, RequireDeterminism: true, EnableSecurityChecks: true}
}

// Compiler retains the VM frontend and builder, targeting deterministic WASI.
func Compiler(dir string) assembly.Config {
	o := options()
	o.ContractStorageDir = dir
	return assembly.CompilerConfig(o)
}

// Execution provides the VM services used by the chain's journal-backed kernel.
// The host adds its own binding, runner wrapper and typed bindings.
func Execution(timeout time.Duration, memoryMB int, engine string) map[string]any {
	graph := assembly.ExecutionConfig(options()).Plugins
	p := map[string]any{"meters": graph["meters"], "validator": graph["validator"]}
	p["wasm"] = map[string]any{
		"use":    "runner/wazero",
		"config": map[string]any{"timeout": timeout.String(), "memoryMB": memoryMB, "engine": engine},
	}
	return p
}
