// Package compiler assembles the offline Go contract toolchain.
package compiler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	"github.com/lengzhao/vm/assembly"
	capcompiler "github.com/lengzhao/vm/cap/compiler"
	_ "github.com/lengzhao/vm/plugins/abi"
	integrity "github.com/lengzhao/vm/plugins/artifact"
	_ "github.com/lengzhao/vm/plugins/builder"
	_ "github.com/lengzhao/vm/plugins/compiler"
	_ "github.com/lengzhao/vm/plugins/frontend/golang"
	_ "github.com/lengzhao/vm/plugins/gas"
	_ "github.com/lengzhao/vm/plugins/policy"
	_ "github.com/lengzhao/vm/plugins/security"
)

// Compile is off-chain tooling: it turns Go contract source into a portable
// package under the deterministic wasip1 policy using the local Go toolchain.
// Consensus execution never compiles; nodes only verify and run packages.
// workDir holds intermediate build output and may be removed afterwards.
func Compile(ctx context.Context, source, workDir string) ([]byte, error) {
	return CompileWithWarnings(ctx, source, workDir, nil)
}

// CompileWithWarnings reports visual ambiguities without making them consensus rules.
func CompileWithWarnings(ctx context.Context, source, workDir string, warn func(string)) ([]byte, error) {
	return compile(ctx, source, workDir, warn, nil)
}

// CompileSource builds a V05 candidate and returns metadata from the actual artifact.
// Errors are local diagnostics, never a consensus rejection decision.
func CompileSource(ctx context.Context, source, workDir string, warn func(string)) ([]byte, Preview, error) {
	var p Preview
	pkg, err := compile(ctx, source, workDir, warn, &p)
	if err != nil {
		return nil, Preview{}, err
	}
	return pkg, p, nil
}

func compile(ctx context.Context, source, workDir string, warn func(string), preview *Preview) ([]byte, error) {
	if workDir == "" {
		return nil, errors.New("contract: workDir required")
	}
	node := func(use string, config, deps map[string]any) map[string]any {
		return map[string]any{"use": use, "config": config, "deps": deps}
	}
	cfg := assembly.Config{Root: "compiler", Plugins: map[string]any{
		"security": node("security/go", nil, nil),
		"policy":   node("policy/go", map[string]any{"enableSecurity": true, "deterministic": true}, map[string]any{"reviewer": "security"}),
		"abi":      node("abi/go", nil, nil),
		"injector": node("gas/injector", nil, nil),
		"profiler": node("gas/profiler", nil, nil),
		"frontend": node("frontend/go", map[string]any{"requireDeterminism": true}, map[string]any{"policy": "policy", "abi": "abi", "injector": "injector", "profiler": "profiler"}),
		"builder":  node("builder/local", nil, nil),
		"compiler": node("compiler/wasip1", map[string]any{"outputDir": workDir, "requireDeterminism": true}, map[string]any{"frontend": "frontend", "builder": "builder"}),
	}}
	compiler, rt, err := assembly.BuildAs[capcompiler.ContractCompiler](ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("contract: assemble compiler: %w", err)
	}
	defer rt.Stop(context.Background())
	linked, err := link(source)
	if err != nil {
		return nil, err
	}
	a, err := compiler.Compile(ctx, linked)
	if err != nil {
		return nil, err
	}
	if err := integrity.Validate(ctx, a); err != nil {
		return nil, err
	}
	if a.ABI == nil {
		return nil, errors.New("contract: missing ABI")
	}
	names := make([]string, 0, len(a.ABI.Functions))
	for _, fn := range a.ABI.Functions {
		names = append(names, fn.Name)
	}
	if err := capcontract.CheckMethods(names); err != nil {
		return nil, &capcompiler.SourceError{Code: capcompiler.SourcePolicy, Cause: err}
	}
	if warn != nil {
		warnSimilar(names, warn)
	}
	code, err := os.ReadFile(a.ExecutablePath)
	if err != nil {
		return nil, err
	}
	if preview != nil {
		*preview, err = describe([]byte(source), linked, a.ABI)
		if err != nil {
			return nil, err
		}
	}
	return artifact.Encode(a, code)
}

func warnSimilar(names []string, warn func(string)) {
	fold := strings.NewReplacer("I", "l", "rn", "m", "vv", "w")
	seen := map[string]string{}
	for _, name := range names {
		key := strings.ToLower(fold.Replace(name))
		if first, ok := seen[key]; ok {
			warn(fmt.Sprintf("visually similar methods %q and %q", first, name))
		} else {
			seen[key] = name
		}
	}
}
