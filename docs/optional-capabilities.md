# Optional runtime capabilities

Chain presets and generated PoW/PoA devnets explicitly wire consumer reports to
startup and the ops module. They describe the selected graph, not chain validity,
liveness or readiness. Reports are read-only and never invoke decoding, pool
selection or observer callbacks.

Startup prints one `Capability:` line per entry. A configured dependency without
an optional extension is `degraded` and prints `WARN capability:` with the
consumer, dependency, interface and fixed fallback reason. Intentionally absent
observers are `disabled`, not warnings. An admin listener configured with an
HTTPObserver lacking AdminObserver also logs a construction-time WARN because
request outcome metrics would otherwise be silently lost.

`GET /capabilities` returns the same entries as a JSON array with
`Cache-Control: no-store`. Attach `api/http/ops` only to `api/http/admin`; the
public HTTP server rejects providers marked AdminOnly. As with the other ops
routes, a preset alone does not open an admin listener: configure its loopback
address, token and audit file as described in production deployment docs.

Example entry:

```json
{"component":"pool","dependency":"protocol/ledger","capability":"AdmissionChecker","status":"degraded","reason":"stateful admission unavailable; stateless validation only"}
```

The pool reports AdmissionChecker enabled only when both a ledger and an actual
checker are active. A pool can still expose ExecutableMempool while running
stateless admission: in that case its executable view contains every candidate.
Storage reports TrustedDecoder fallback to full validation. Replication reports
ExecutableMempool fallback to all candidates. Ops reports MempoolInspector
fallback to Candidates, with deferred and byte counters unavailable. Observer
reports cover storage, pool, coordinator/importer, sync, HTTP, PoW and PoA.

## Custom graphs

Register `node/capabilities` explicitly in the binary, alongside the selected
implementation registrations. Its config names correspond one-to-one with its
Reporter sources. Each source must implement `cap/capability.Reporter`.
Only include consumers that are actually used by that graph. Add a source when
adding a new consumer: this is explicit dependency injection, not global plugin
discovery. Custom graphs that omit report dependencies continue to work but do
not get the complete graph report. Third-party implementations can provide the
same small read-only Reporter contract.

```yaml
capability-snapshot:
  use: node/capabilities
  config: {names: [ledger, pool, api]}
  deps: {sources: [ledger, pool, api]}
api-ops:
  use: api/http/ops
  deps: {ledger: ledger, pool: pool, capabilities: capability-snapshot}
main:
  use: node/application
  deps: {node: node, apis: [api], capabilities: api-ops}
```

The snapshot owns a copy of consumer entries and sorts them. Ops adds its local
inspector check; main borrows that very ops Reporter, so startup and HTTP have
the same view without a snapshot/ops dependency cycle. Sources must not depend
on ops or an admin server containing ops. For example, an admin server's own
Reporter can be used independently, but cannot be made an upstream source of
its ops module. The admin's only secondary-interface fallback is warned at
construction independently of this wiring.

An explicitly configured observer that fails its required interface is rejected
by PluginKit dependency type checking. Optional secondary extensions (such as
AdminObserver on an HTTPObserver) are reported as degraded. No configuration
values, filesystem paths, tokens or raw dependency errors belong in entries.

## Boundary migration in GCK-23

HTTP query contracts live in `cap/query/{account,bitcoin,evm,utxo}`. Existing model
query types are aliases of those DTOs, retaining their fields and JSON encoding;
HTTP adapters accept capabilities of the active model rather than its concrete
engine pointer. UTXO wallet callers update the import from `keystore/wallet` to
`model/utxo/wallet`. Pure asset, OS resource and state-tree implementations moved
from domain packages to `internal/{asset,resource,statetree}`; external consumers
cannot import these internal helpers. There are no compatibility packages at
the removed paths. The branch policy/state formats and query wire formats are
unchanged; storage accepts BranchPolicy via cap/chain instead of constructing
protocol/work. Custom WorkProtocol wrappers must expose BranchPolicy or inject
a policy explicitly, otherwise storage remains linear.

The dependency guard checks the current Go build context (including test imports)
and is also run in Linux CI. It does not enumerate arbitrary custom build tags;
run it with the same GOOS/GOARCH/GOFLAGS as any additional supported build.
