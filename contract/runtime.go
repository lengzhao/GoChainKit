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
	"github.com/lengzhao/vm/assembly"
	capartifact "github.com/lengzhao/vm/cap/artifact"
	vmcontract "github.com/lengzhao/vm/cap/contract"
	capexecution "github.com/lengzhao/vm/cap/execution"
	capgas "github.com/lengzhao/vm/cap/gas"
	cappolicy "github.com/lengzhao/vm/cap/policy"
	caprunner "github.com/lengzhao/vm/cap/runner"

	// Exactly the vm plugins of the execution graph built by Open.
	_ "github.com/lengzhao/vm/plugins/deployment"
	"github.com/lengzhao/vm/plugins/execution"
	_ "github.com/lengzhao/vm/plugins/gas"
	_ "github.com/lengzhao/vm/plugins/policy"
	_ "github.com/lengzhao/vm/plugins/runner/wazero"

	"github.com/lengzhao/GoChainKit/cap/capability"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/contract/vmpreset"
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

// Config configures one runtime. CacheDir is required for the default materializer; relative
// paths are resolved by the caller (normally against the node data directory).
type Config struct {
	CrossByteGas  uint64 `json:"crossByteGas,omitempty"`
	CrossMaxInput uint64 `json:"crossMaxInput,omitempty"`
	CrossSendGas  uint64 `json:"crossSendGas,omitempty"`
	CacheDir      string `json:"cacheDir"`
	MaxGas        uint64 `json:"maxGas"`
	MemoryMB      int    `json:"memoryMB"`
	MaxCallDepth  int    `json:"maxCallDepth"`
	Timeout       string `json:"timeout"`
	// Engine selects the wazero engine: "compiler" (default) or "interpreter".
	// Both implement the same Wasm semantics; it is not a consensus parameter.
	Engine string `json:"engine"`
}

// Runtime executes deployed contracts against the journal supplied per call.
// It holds no ledger, global code table or chain state of its own.
type Runtime struct {
	exec         capexecution.TransactionExecutor
	validator    cappolicy.ArtifactValidator
	code         vmcontract.ContractReader
	materializer ArtifactMaterializer
	maxGas       uint64
	maxDepth     int
	identity     capcontract.RuntimeID
	vm           *assembly.Lifecycle
}

var _ capcontract.Engine = (*Runtime)(nil)

// Deps replaces local code access without changing the chain's artifact policy.
// Readers must preserve the call journal, source binding and execution context.
// Injected dependencies are owned by the enclosing graph.
type Deps struct {
	Reader       vmcontract.ContractReader `json:"reader,omitempty"`
	Materializer ArtifactMaterializer      `json:"materializer,omitempty"`
}

type services struct {
	Wasm      caprunner.Runner             `json:"wasm"`
	Binding   vmcontract.ContractValidator `json:"binding"`
	Runner    caprunner.Runner             `json:"runner"`
	Meters    capgas.GasMeterFactory       `json:"meters"`
	Validator cappolicy.ArtifactValidator  `json:"validator"`
}

func init() {
	pluginkit.Register("contract/vm", func(c Config, d Deps) (*Runtime, error) { return OpenWithDeps(context.Background(), c, d) })
}

// Open assembles the vm execution graph: deterministic wasip1 artifact policy,
// gas metering, the wazero runner and a chain-state contract reader.
func Open(ctx context.Context, c Config) (*Runtime, error) {
	return OpenWithDeps(ctx, c, Deps{})
}

// OpenWithDeps uses the same reader for preflight and all VM call frames.
func OpenWithDeps(ctx context.Context, c Config, d Deps) (*Runtime, error) {
	if (d.Reader != nil && capability.IsNil(d.Reader)) || (d.Materializer != nil && capability.IsNil(d.Materializer)) {
		return nil, errors.New("contract: nil code dependency")
	}
	var err error
	if d.Materializer == nil {
		if c.CacheDir == "" {
			return nil, errors.New("contract: cacheDir required")
		}
		dir, err := filepath.Abs(c.CacheDir)
		if err != nil {
			return nil, fmt.Errorf("contract: cacheDir: %w", err)
		}
		d.Materializer, err = NewMaterializer(MaterializerConfig{Directory: dir})
		if err != nil {
			return nil, err
		}
	}
	if d.Reader == nil {
		d.Reader, err = NewReader(d.Materializer)
		if err != nil {
			return nil, err
		}
	}
	if c.MaxGas == 0 {
		c.MaxGas = DefaultMaxGas
	}
	if c.CrossSendGas == 0 {
		c.CrossSendGas = CrossChainSendGas
	}
	if c.CrossMaxInput == 0 {
		c.CrossMaxInput = CrossChainMaxInput
	}
	if c.CrossMaxInput > shardcap.MaxCallInput {
		return nil, fmt.Errorf("contract: crossMaxInput exceeds %d bytes", shardcap.MaxCallInput)
	}
	if c.CrossByteGas > 0 && (c.CrossSendGas >= c.MaxGas || c.CrossByteGas > (c.MaxGas-c.CrossSendGas-1)/c.CrossMaxInput) {
		return nil, fmt.Errorf("contract: crossByteGas at crossMaxInput leaves no destination budget")
	}
	if c.CrossSendGas != CrossChainSendGas && c.CrossSendGas >= c.MaxGas {
		return nil, fmt.Errorf("contract: crossSendGas must be below maxGas")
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
	plugins := vmpreset.Execution(timeout, c.MemoryMB, c.Engine)
	plugins["binding"] = map[string]any{"use": "contract/vm/binding"}
	plugins["runner"] = map[string]any{"use": runnerPlugin, "config": map[string]any{"crossSendGas": c.CrossSendGas, "crossByteGas": c.CrossByteGas, "crossMaxInput": c.CrossMaxInput}, "deps": map[string]any{"inner": "wasm"}}
	deps, vm, err := assembly.BuildInto[services](ctx, plugins)
	if err != nil {
		return nil, fmt.Errorf("contract: assemble vm: %w", err)
	}
	// The outer graph owns code access. Bind it directly to the same VM
	// services used by deployment, without resolving instances by name.
	exec, err := execution.NewKernel(execution.Options{
		MaxCallDepth: c.MaxCallDepth, MaxGasLimit: c.MaxGas,
		EnableGasMetering: true, ExecutionTimeout: timeout,
	}, execution.Deps{
		Objects: objectService{}, Contracts: d.Reader, Runner: deps.Runner, Meters: deps.Meters,
		Validator: deps.Validator, Binding: deps.Binding,
	})
	if err != nil {
		return nil, errors.Join(err, vm.Stop(context.Background()))
	}
	// The consensus parameters are part of the identity, so chains binding it
	// cannot mix nodes that would execute the same call differently.
	id := capcontract.RuntimeID(fmt.Sprintf("%s/leases=v2/crosschain=v1/maxGas=%d/memoryMB=%d/maxCallDepth=%d", RuntimeID, c.MaxGas, c.MemoryMB, c.MaxCallDepth))
	if c.CrossSendGas != CrossChainSendGas {
		id += capcontract.RuntimeID(fmt.Sprintf("/crossSendGas=%d", c.CrossSendGas))
	}
	if c.CrossByteGas != 0 {
		id += capcontract.RuntimeID(fmt.Sprintf("/crossByteGas=%d", c.CrossByteGas))
	}
	if c.CrossMaxInput != CrossChainMaxInput {
		id += capcontract.RuntimeID(fmt.Sprintf("/crossMaxInput=%d", c.CrossMaxInput))
	}
	return &Runtime{exec: exec, code: d.Reader, materializer: d.Materializer, validator: deps.Validator, maxGas: c.MaxGas, maxDepth: c.MaxCallDepth, identity: id, vm: vm}, nil
}

// Identity is RuntimeID followed by the consensus parameters maxGas,
// memoryMB, maxCallDepth and non-default cross-chain send parameters.
func (r *Runtime) MaxCallDepth() int               { return r.maxDepth }
func (r *Runtime) Identity() capcontract.RuntimeID { return r.identity }

// Stop releases the vm graph. Calls in progress must have returned.
func (r *Runtime) Stop(ctx context.Context) error { return r.vm.Stop(ctx) }

// Close lets PluginKit release an offline graph that never started a node.
func (r *Runtime) Close(ctx context.Context) error { return r.Stop(ctx) }
