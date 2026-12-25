// Package contract runs Go contracts compiled by github.com/lengzhao/vm as a
// cap/contract Runtime. Code, deployment records and contract state all live in
// the caller's journal, so the chain alone decides commit and rollback; the
// local cache directory only holds digest-verified copies that can be rebuilt
// from chain state at any time.
package contract

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
	"github.com/lengzhao/vm/assembly"
	capartifact "github.com/lengzhao/vm/cap/artifact"
	capexecution "github.com/lengzhao/vm/cap/execution"
	cappolicy "github.com/lengzhao/vm/cap/policy"

	// Exactly the vm plugins of the execution graph built by Open.
	_ "github.com/lengzhao/vm/plugins/deployment"
	_ "github.com/lengzhao/vm/plugins/execution"
	_ "github.com/lengzhao/vm/plugins/gas"
	_ "github.com/lengzhao/vm/plugins/policy"
	_ "github.com/lengzhao/vm/plugins/runner/wazero"
	_ "github.com/lengzhao/vm/plugins/security"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
)

// RuntimeID binds the artifact target, controller runtime and gas rules. A vm
// upgrade that changes either version yields a different identity, so chains
// must opt in through configuration instead of silently changing semantics.
const RuntimeID capcontract.RuntimeID = "vm/wasip1/" + capartifact.ArtifactRuntimeVersion + "/" + capartifact.ArtifactGasVersion

// Defaults. MemoryMB and MaxCallDepth are consensus rules: every node of a
// chain must use the same values. Timeout is a local safety net only.
const (
	DefaultMaxGas       = 10_000_000
	DefaultMemoryMB     = 128
	DefaultMaxCallDepth = 8
	DefaultTimeout      = 30 * time.Second
)

// Config configures one runtime. CacheDir is required and node-local; relative
// paths are resolved by the caller (normally against the node data directory).
type Config struct {
	CacheDir     string `json:"cacheDir"`
	MaxGas       uint64 `json:"maxGas"`
	MemoryMB     int    `json:"memoryMB"`
	MaxCallDepth int    `json:"maxCallDepth"`
	Timeout      string `json:"timeout"`
	// Engine selects the wazero engine: "compiler" (default) or "interpreter".
	// Both implement the same Wasm semantics; it is not a consensus parameter.
	Engine string `json:"engine"`
}

// Runtime executes deployed contracts against the journal supplied per call.
// It holds no ledger, global code table or chain state of its own.
type Runtime struct {
	exec      capexecution.TransactionExecutor
	validator cappolicy.ArtifactValidator
	code      *codeStore
	maxGas    uint64
	maxDepth  int
	identity  capcontract.RuntimeID
	vm        *assembly.Runtime
}

var _ capcontract.Engine = (*Runtime)(nil)

func init() {
	pluginkit.Register("contract/vm", func(c Config) (*Runtime, error) { return Open(context.Background(), c) })
}

// Open assembles the vm execution graph: deterministic wasip1 artifact policy,
// gas metering, the wazero runner and a chain-state contract reader.
func Open(ctx context.Context, c Config) (*Runtime, error) {
	if c.CacheDir == "" {
		return nil, errors.New("contract: cacheDir required")
	}
	cacheDir, err := filepath.Abs(c.CacheDir)
	if err != nil {
		return nil, fmt.Errorf("contract: cacheDir: %w", err)
	}
	if c.MaxGas == 0 {
		c.MaxGas = DefaultMaxGas
	}
	if c.MemoryMB == 0 {
		c.MemoryMB = DefaultMemoryMB
	}
	if c.MaxCallDepth == 0 {
		c.MaxCallDepth = DefaultMaxCallDepth
	}
	timeout := DefaultTimeout
	if c.Timeout != "" {
		if timeout, err = time.ParseDuration(c.Timeout); err != nil || timeout <= 0 {
			return nil, fmt.Errorf("contract: invalid timeout %q", c.Timeout)
		}
	}
	if c.Engine == "" {
		c.Engine = "compiler"
	}
	node := func(use string, config, deps map[string]any) map[string]any {
		n := map[string]any{"use": use}
		if config != nil {
			n["config"] = config
		}
		if deps != nil {
			n["deps"] = deps
		}
		return n
	}
	cfg := assembly.Config{Root: "kernel", Plugins: map[string]any{
		"security":  node("security/go", nil, nil),
		"policy":    node("policy/go", map[string]any{"enableSecurity": true, "deterministic": true}, map[string]any{"reviewer": "security"}),
		"validator": node("policy/artifact", map[string]any{"targetOS": "wasip1", "targetArch": "wasm", "requireDeterminism": true}, map[string]any{"policy": "policy"}),
		"binding":   node("deployment/validator", nil, nil),
		"meters":    node("gas/meters", nil, nil),
		"contracts": node(codePlugin, map[string]any{"directory": cacheDir}, nil),
		"wasm":      node("runner/wazero", map[string]any{"timeout": timeout.String(), "memoryMB": c.MemoryMB, "engine": c.Engine}, nil),
		"runner":    node(runnerPlugin, nil, map[string]any{"inner": "wasm"}),
		"kernel": node("execution/default",
			map[string]any{"maxCallDepth": c.MaxCallDepth, "maxGasLimit": c.MaxGas, "enableGasMetering": true, "executionTimeout": timeout.String()},
			map[string]any{"contracts": "contracts", "runner": "runner", "meters": "meters", "validator": "validator", "binding": "binding"}),
	}}
	exec, vm, err := assembly.BuildAs[capexecution.TransactionExecutor](ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("contract: assemble vm: %w", err)
	}
	// The consensus parameters are part of the identity, so chains binding it
	// cannot mix nodes that would execute the same call differently.
	id := capcontract.RuntimeID(fmt.Sprintf("%s/crosschain=v1/maxGas=%d/memoryMB=%d/maxCallDepth=%d", RuntimeID, c.MaxGas, c.MemoryMB, c.MaxCallDepth))
	r := &Runtime{exec: exec, maxGas: c.MaxGas, maxDepth: c.MaxCallDepth, identity: id, vm: vm}
	r.code, _ = instance[*codeStore](vm.Result, "contracts")
	r.validator, _ = instance[cappolicy.ArtifactValidator](vm.Result, "validator")
	if r.code == nil || r.validator == nil {
		_ = vm.Stop(context.Background())
		return nil, errors.New("contract: incomplete vm graph")
	}
	return r, nil
}

func instance[T any](result *build.Result, id string) (T, bool) {
	var zero T
	for _, i := range result.Instances {
		if i.ID == id {
			v, ok := i.Value.(T)
			return v, ok
		}
	}
	return zero, false
}

// Identity is RuntimeID followed by the consensus parameters maxGas,
// memoryMB and maxCallDepth.
func (r *Runtime) MaxCallDepth() int               { return r.maxDepth }
func (r *Runtime) Identity() capcontract.RuntimeID { return r.identity }

// Stop releases the vm graph. Calls in progress must have returned.
func (r *Runtime) Stop(ctx context.Context) error { return r.vm.Stop(ctx) }

// Close lets PluginKit release an offline graph that never started a node.
func (r *Runtime) Close(ctx context.Context) error { return r.Stop(ctx) }
