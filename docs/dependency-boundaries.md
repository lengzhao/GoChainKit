# Dependency boundaries

`make dependencies` uses `go list -json ./...` to check direct production,
internal-test and external-test imports. `make ci` runs this guard and its
counterexample tests. `make dependencies-negative` temporarily injects a real
forbidden production and test imports into core and proves make ci rejects them; cleanup
runs even on failure. Set `GO` to select the Go executable.

Rules apply to resolved module import paths:

- Every core package has no imports of any other package in this module,
  including cap and core subpackages. Tests have the same restriction.
- Every cap package imports only core or cap within this module. Tests have
  the same restriction.
- Implementation packages import core/cap and packages in their own top-level
  domain. For example storage/backend is available to storage, while protocol
  is available to storage only through a core/cap contract.
- Implementation test files may compose domains. Production packages below
  cmd and tests are composition and integration entry points.

Only four shared helpers are available across implementation domains:
`common/asset`, `common/jsoncodec`, `common/statetree` and `common/wirecodec`.
They may import the standard library, core/cap and these helpers. Only
wirecodec and its test fixture may import fxamacker/cbor directly.

The ops adapter owns `api/http/ops/resource`. Command-line tools share
`cmd/amountcli`. The UTXO model handles narrowing to its native amount,
and the shard manifest owns address placement. Gateway response types live
in `cap/query/transferapi` so client and server share the HTTP contract.

The fixtures are `tests/modeltest`, `tests/routertest`, `tests/wiretest`,
`tests/testbackend` and `tests/testprotocol`.
Their only implementation imports are the exact edges routertest →
network/router and testbackend → storage/backend. New implementation edges are
rejected. Only actual test files and tests/* packages may import fixtures;
production consumers, including cmd/*, cannot use them to bridge domains.

The devnet initializer resolves a profile by name and records it in the manifest.
Only `node/devnet/utxopow` selects PoW, network identity and key storage.
The authority generator selects its own key storage. The generic initializer
has no dependency on either generator.

Offline wallets accept signing material from their callers. HTTP transport lives
in `client/httpapi`, gateway and UTXO endpoints in their respective clients,
and account receipt interpretation in `client/account`. The dependency check
rejects transitive HTTP and key storage imports in wallets.
The wallet command uses `contract/compiler` for local builds. The execution
runtime in `contract` loads no compiler plugins, and offline builds require
neither the runtime nor the shard coordinator.

Storage discovers BranchPolicy through cap/chain, or accepts an explicitly
injected policy. It does not construct protocol/work. powkv advertises that
capability itself and delegates to the same cumulative-work/v1 implementation,
preserving the policy identity and big-endian cumulative score. Composed
protocols already advertise their own policy.

## Shard profiles

The platform manifest selects a PluginKit constructor named
`shard/profile/<profile>`. The node and shard CLI import `shard/accountpoa` and
`shard/accountbatchbft` independently. They register `account-poa` and `account-batchbft`. A host building a graph
must import the selected profile. Constructors return a fresh
`*shard.Profile` and must not open resources. Check the error from `Manifest.Normalize()` before deriving identities.
Profile defaults run before the generic delay default. Reading or validating the default
manifest uses the zero value of `ManifestRules` without loading a node plugin.
Other formats require their profile even for validation. Planning resolves
the full profile for every format. NewTopology resolves the profile once
and reuses it for subsequent extensions. ManifestRules.Registrations
selects ByShardID or RootExecution independently of ChildAuthority.
A nil authority inherits the parent roster. BatchBFT timing defaults and validation
live in protocol/composed/batchbft/timing. The account-batchbft profile imports just
that subpackage for timing.

The root `shard` package depends on core, cap and shared helpers within this
module. `shard/accountbatchbft` selects the management handoff rules, hub, choice
and finalizer. `shard/account` has composition exceptions for the concrete
model, signature verifier, composed protocol, PoA, VM and journal. It owns
the matching offline genesis and online chain configuration. The planner
opens a genesis builder once per plan, shares a frozen topology across shards
and releases resources on success and failure. Each result carries a block
ID, binding, timestamp and encoded neighbor header.

To customize node roles, start with `accountpoa.NewProfile()` in a new
profile constructor, set `Plugins` and `Policy`, and register the constructor
in every binary that derives identities or builds graphs. Roles must support
the configuration and dependency types supplied by the graph. A new chain
implementation must supply matching `OpenGenesis` and `ConfigureChain`
functions. OpenGenesis receives the selected *Profile and *Manifest.
The account profile shares its protocol graph with live nodes. Its offline
protocol/composed/genesis builder only produces a genesis envelope and
cannot serve as a live protocol. ConfigureChain receives fresh *NodeParts
for each render. Declare bindings, recovery resources, workers, producer
and API limits there before the graph renders the node. Full, local and dynamically adopted shards use the selected profile.
The default and its explicit spelling share a platform ID. A different profile
name changes the platform ID, including when it only changes local policy.

The expander shares a `cap/shard.NeighborHub` with dynamically adopted nodes.
The neighbor server registers a `LocalChain` and releases its registration
when closed. The hub must reject duplicate registrations and make each
release idempotent, even after another server registers the same shard.

## Shard expansion

The expander asks the root protocol for a `cap/shard.ConfirmationReader`.
Composed protocols delegate to their choice plugin. Each PoA reader reuses
the exact-head cache and keeps its own replay state for cache misses. A
custom root protocol must implement `cap/shard.ConfirmationProvider` to
support expansion. Ordinary nodes do not need this capability.

The expander's `registry` dependency reads a finalized snapshot. Generated
graphs select `model/account/shard-registry`. The registry dependency is required. A replacement reader
must return the complete registry and leave snapshot ownership to the caller.
Topology adoption consumes the records defined in `cap/shard`.

## Offline assembly

`node/assembly.LoadFile[T]` decodes the same bounded graph as node startup
and builds the named plugin with its dependencies. Verify, prune and restore
request only the ledger capabilities each operation uses. The caller manages
the resulting lifecycle, including whether to start the ledger.

## Shard command plugins

The executable assembles five groups through `command.Registry`. Each group
exports `Register` and owns its handlers. Only the executable imports groups
together. Registration also supplies the usage list.

| Group | Commands |
| --- | --- |
| platform | init, keygen, config, create, expand, registry |
| gateway | gateway |
| loadtest | bench, probe |
| checks | isolation, modes, signers |
| audit | audit |

Shared packages provide network layout types (`workspace`), keystore access
(`keys`), node queries (`nodeapi`) and dispatch (`command`). A new group
can register in the executable without editing another group. Integration
tests may compose multiple groups.
