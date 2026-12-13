# GCK-23 dependency guard and capability report — approved A design

Baseline: `a3d0b2f246c2a55afcdbb0e78c82694514288d36` (PR #35).

## Intent and constraints

Prevent implementation coupling from returning after the layout migration, and make optional runtime behavior visible. Preserve chain rules, state formats, existing HTTP behavior and PluginKit construction. No runtime service, background collector or persisted capability state is needed.

## Inspection findings requiring a scope decision

The current production import graph already conflicts with the literal task rule. Examples:

- `api/http/{account,bitcoin,evm,utxo}` imports concrete `model/*` engines, DTOs and readers. EVM routes store `*evm.Engine` and use model-specific call request/errors; changing imports alone cannot remove this coupling.
- `api/http/ops` imports `node/resource` for OS resource probes.
- `keystore/wallet` imports `api/http/utxo`, `model/asset` and `model/utxo`.
- `protocol/internal/scheme` imports `storage/statetree`; `storage` imports `protocol/work`.
- `protocol/composed` imports `model/asset`.
- `node/devnet` and `node/devnet/authority` construct concrete keystore/model/network/protocol objects outside cmd or tests.
- Multiple domains use `internal/jsoncodec`, a shared utility rather than a contract package.

Go list completed with a writable build cache and the installed Go 1.26.1 binary. It emitted a module-cache write warning. This was import inspection, not a passing CI/test claim. Same-domain subpackages are treated as one implementation domain in this analysis; enforcing separation between every individual package is stricter still and needs explicit agreement.

## Approaches

**A — strict rule plus prerequisite decoupling (recommended to meet the stated criterion).** Move consumer-facing query DTOs/interfaces into appropriately scoped cap packages; concrete engines implement those interfaces and HTTP code consumes them. Move shared algorithms/probes to an agreed shared ownership location, or expose their results through injected capabilities. Remove storage's protocol-specific default policy construction by explicit policy injection. Put concrete devnet composition in a designated composition boundary. Agree whether pure shared utilities and assembly entry points may be explicit, narrow exceptions. This is a contract/ownership refactor in addition to a CI script, with broader compatibility and regression work.

**B — protect the current baseline with an explicit reviewed exception manifest.** Reject all new violating edges, list each existing exception with its owner and rationale, and progressively remove them. Smaller change, but it does not meet the task's literal requirement that implementations interact only through core/cap. It must not be presented as strict compliance.

Do not silently allow all model, protocol, node or internal imports: that would make the guard ineffective.

## Guard after the scope decision

Use `go list -json` direct imports and module identity. Core may import no other internal domain; cap may import only core/cap. Implementations may import their own domain and core/cap, subject only to explicitly approved composition/utility rules. Check production files, and check test imports separately so tests cannot bypass core/cap layering unintentionally. cmd and designated integration tests are the task's stated exceptions. Sort diagnostics for stable CI output and include source and target package paths. Add a Makefile target required by `make ci` and counterexample tests exercising core-to-cap, cap-to-implementation, and implementation-to-implementation violations plus allowed edges. Verify a real injected forbidden import makes the make target fail.

## Optional capability reporting

Represent each check with component, dependency, capability, status (`enabled`, `disabled`, `degraded`) and a fixed reason without config values or secrets. Evaluate actual injected instances at the consumer, not just the configured provider's advertised interfaces: AdmissionChecker also depends on a ledger, and a pool exposing ExecutableMempool alone does not prove admission is active.

Use a small read-only provider contract in cap for component reports. Collect those reports through explicit dependencies into a snapshot for the application startup output and ops. Avoid a process-global mutable registry: separate graphs in one process must not contaminate each other. Ops exposes `GET /capabilities` on its existing admin-only route provider, with JSON and no-store. Startup writes a deterministic capability summary before node execution; configured dependencies whose optional capabilities are absent produce WARN with the affected component and fallback reason. Optional observers absent by choice are disabled; declared-but-missing observers must be surfaced by construction validation/reporting rather than silently ignored.

Tests cover active and degraded admission, trusted decoding fallback, executable pool and inspector fallback, absent/configured observers, typed nil dependencies, read-only HTTP behavior, stable ordering, snapshot isolation and startup WARN output. Existing startup/preset tests prove the configured report is wired, rather than only testing an unused helper.

## Acceptance and delivery

After design approval, write an implementation plan, implement and run meaningful negative tests, `make ci`, integration/preset startup and reopen regressions. Record skipped tooling accurately. Push a PR to `lengzhao/GoChainKit`; after checks pass, merge under the existing explicit authorization. Verify actual main merge state before submitting the Taskloom result. No deployment is in scope.

Approved: A, Taskloom owner answer sequence 1551. Implementation decisions: same-domain subpackages may import each other; the exact pure helper packages and devnet composition edges are documented in docs/dependency-boundaries.md. Ops combines the immutable upstream snapshot with its local inspector report; startup receives that same ops Reporter to avoid a dependency cycle. See docs/optional-capabilities.md for custom graph wiring and migration.
