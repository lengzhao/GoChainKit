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
	"github.com/lengzhao/GoChainKit/contract/vmpreset"
	"github.com/lengzhao/pluginkit/build"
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
	cfg := vmpreset.Compiler(workDir)
	var pkg []byte
	err := build.WithRoot(ctx, cfg.Plugins, cfg.Root, func(ctx context.Context, compiler capcompiler.ContractCompiler) error {
		var err error
		pkg, err = compilePackage(ctx, compiler, source, warn, preview)
		return err
	})
	if err != nil {
		return nil, err
	}
	return pkg, nil
}

func compilePackage(ctx context.Context, compiler capcompiler.ContractCompiler, source string, warn func(string), preview *Preview) ([]byte, error) {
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
