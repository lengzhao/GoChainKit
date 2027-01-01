// Package contract defines optional deterministic contract execution. No runtime,
// compiler, journal implementation or deployment transaction is supplied here.
package contract

import (
	"context"
	"errors"
	"strconv"

	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/core"
)

// RuntimeID binds instruction semantics, metering and artifact format versions.
type RuntimeID string

// Artifact.ID is a content address over Runtime and Code with a versioned,
// deterministic encoding; loaders verify it before execution. No local paths.
type Artifact struct {
	ID      core.ID
	Runtime RuntimeID
	Code    []byte
}
type CodeProvider interface {
	Code(context.Context, core.ID) (Artifact, error)
}

// Compiler is off-chain tooling: sources/options are canonical bytes defined by
// its format. Output must be reproducible; timestamps/local paths cannot affect
// chain identity. Deployment addressing belongs to the protocol, not compiler.
type Compiler interface {
	Compile(context.Context, []byte) (Artifact, error)
}
type Request struct {
	Code     core.ID
	Caller   core.ID
	Contract core.ID
	Method   string
	Input    []byte
	Budget   uint64
}
type Status uint8

const (
	Success Status = iota
	Revert
	OutOfGas
)

type Result struct {
	Status Status
	Output []byte
	Used   uint64
}
type Event struct {
	Kind string
	Data []byte
}

// Host provides isolated state and agreed execution context. Caller/Contract are
// opaque identities, not forced accounts. Events are execution-local and must
// roll back together with journal changes. Assets/cross-calls are extra optional
// interfaces owned by their consumers, not mandatory methods on this Host.
type Host interface {
	State() state.Journal
	Context() model.ExecutionContext
	Emit(context.Context, Event) error
}

// Runtime reports deterministic execution failure as Result, local faults as
// error. On Revert/OutOfGas callers discard this invocation's state/events, while
// chain-specific nonce/fee changes can live outside that checkpoint. Used never
// exceeds Budget. Context cancellation/local deadlines are errors, never agreed
// OutOfGas. Inputs are read-only; result bytes are caller-owned.
type Runtime interface {
	Identity() RuntimeID
	Execute(context.Context, Request, Host) (Result, error)
}

// DepthLimit optionally declares a shared limit for the entire call tree.
// A router must preserve it across runtime boundaries.
type DepthLimit interface{ MaxCallDepth() int }

// ErrRejected marks a deterministic deployment rejection: every node reaches
// the same verdict from the same state and package.
var ErrRejected = errors.New("contract: deployment rejected")

// Deployer binds a code package to its code address inside the journal. The
// address depends on the package alone (no chain, shard, deployer, nonce or
// initial state), so one package has one address on every chain and cannot be
// redeployed or replaced there. It is atomic on the journal. Errors wrapping
// ErrRejected are agreed outcomes; any other error is a local fault.
type Deployer interface {
	Deploy(context.Context, state.Journal, []byte) (core.ID, error)
}

// Engine is a runtime that also accepts deployments. A router implements
// this same interface. Its identity binds the routing scheme and child
// identities. Persist any address-to-runtime mapping in the deployment
// journal so replay, rollback and nested calls see the same routing.
type Engine interface {
	Runtime
	Deployer
}

// DefaultCrossSendGas is the original fixed VM send charge, excluding the destination budget.
const DefaultCrossSendGas = 20_000

// DefaultCrossMaxInput preserves the original VM Send limit in bytes.
const DefaultCrossMaxInput = 768

// CrossChain is the trusted sharding context a chain binds to one top-level
// contract call. Hosts offering it implement CrossChainHost; contracts reach
// it through the crosschain library and the runtime, never through call
// arguments, so a caller cannot choose the source shard or sending contract.
type CrossChain interface {
	// Shard is the executing shard.
	Shard() uint64
	// Neighbor reports whether target is a live neighbor this block may send to.
	Neighbor(target uint64) bool
	// Inbound returns the source shard and message ID when the call was
	// started by a cross-chain message, ok false for user transactions.
	Inbound() (source uint64, id [32]byte, ok bool)
	// SourceContract identifies the authenticated sending contract.
	SourceContract() core.ID
	// Send returns the message ID of a queued call on
	// target with gas as its budget. The runtime charges gas to the sending
	// call first. An error is an agreed failure that reverts the call.
	Send(contract, destination core.ID, target uint64, gas uint64, input []byte) ([32]byte, error)
}

// CrossChainHost is a Host that binds a CrossChain context.
type CrossChainHost interface {
	Host
	CrossChain() CrossChain
}

// CrossChainCaller is the caller identity of a call delivered from source.
// Account senders are hex addresses and contracts "contract_<hex>", so no
// user or contract can claim it.
func CrossChainCaller(source uint64) core.ID {
	return core.ID("crosschain/" + strconv.FormatUint(source, 10))
}
