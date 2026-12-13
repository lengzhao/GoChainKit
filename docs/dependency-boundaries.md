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

The following exact pure utility packages are available across domains:
`internal/asset` (asset identifiers and balances), `internal/jsoncodec` (strict
JSON decoding), `internal/resource` (OS resource limit inspection), and
`internal/statetree` (deterministic state tree). These utilities may import only
standard library packages, core/cap and these exact pure utilities. They cannot
import third-party packages or implementation domains. Moving an implementation
under internal does not make it exempt.

The exact test fixture packages `internal/modeltest`, `internal/routertest`,
`internal/testbackend`, and `internal/testprotocol` are test fixtures.
Their only implementation imports are the exact edges routertest →
network/router and testbackend → storage/backend. New implementation edges are
rejected. Only actual test files and tests/* packages may import fixtures;
production consumers, including cmd/*, cannot use them to bridge domains.

Two exact configuration-generation entry points have explicit composition
imports: node/devnet may import keystore, model/utxo/wallet, network/identity and protocol/composed/pow;
node/devnet/authority may import keystore, keystore/ed25519 and keystore/secret.
These exceptions do not cover descendants, other node packages, or newly added
implementation dependencies. Their pure asset helpers use internal/asset.
node/assembly and node/startup require no exception: their node dependencies
remain in the same domain.

Storage discovers BranchPolicy through cap/chain, or accepts an explicitly
injected policy. It does not construct protocol/work. powkv advertises that
capability itself and delegates to the same cumulative-work/v1 implementation,
preserving the policy identity and big-endian cumulative score. Composed
protocols already advertise their own policy.
