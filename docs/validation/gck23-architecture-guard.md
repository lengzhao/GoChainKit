# GCK-23 validation

Base: `a3d0b2f246c2a55afcdbb0e78c82694514288d36` (PR #35). Owner approved strict option A in Taskloom sequence 1551.

Environment: macOS arm64, installed Go 1.26.1, `GOTOOLCHAIN=local`, writable `GOCACHE=/tmp/gck23-go-cache`. Real node/network tests used temporary state and loopback listeners outside the sandbox. No existing service or production data was used.

Passed:

- `make ci`: dependency direction checks and seven counterexample tests, gofmt, build, vet and complete `go test -race ./...`, including integration (53.986s). Local promtool/amtool checks were explicitly skipped because the tools are absent; pinned-tool checks remain in GitHub CI.
- `make dependencies-negative`: injected both production and test core→cap imports make the actual `make ci` command fail before build; each temporary source is removed even on failure. Clean graph rechecked afterward.
- Every shipped preset startup/reopen and generated PoW/PoA devnet tests, as part of the full suite. Explicit startup test with a required-only protocol wrapper produced WARN for missing AdmissionChecker and TrustedDecoder.
- Active query-capability wrappers returned their own account/UTXO/Bitcoin/EVM values through unchanged HTTP wire formats, proving adapters no longer require concrete engine pointers. Typed nil activity checks and Bitcoin's narrow dependency checks passed.
- Shared startup/ops report equality, read-only GET route and rejection of POST, absence of inspector/executable/trusted capabilities, admission's ledger prerequisite, snapshot ordering/copy isolation, intentionally absent observers and disabled admin observers. After replacing the shared-report test's short timeout with API readiness cancellation, its final form passed `go test -race ./node/assembly -run TestStartupAndOpsUseSameConsumerReport -count=1`.
- `bash scripts/production-drill.sh`: DRILL PASSED; real temporary PoA chain, authenticated GET /capabilities with admission/inspector enabled, public /capabilities returns 404, metrics/audit, online backup/restore, pruning, migration and matching heads. The composed protocol correctly warns that it lacks TrustedDecoder.
- Independent whole-branch review found no Important/Critical defects. The optional finding that a disabled admin listener advertised active observers was fixed and its regression observed failing before the fix, then passing. Configured HTTP observers missing AdminObserver now emit construction WARN and report degraded.
- `git diff --check`.

The dependency guard checks the active Go build context; Linux CI checks Linux. Custom tags/other platforms need the corresponding GOOS/GOARCH/GOFLAGS invocation. Exact utility/composition exceptions and import migrations are documented in dependency-boundaries.md and optional-capabilities.md. The removed helper/wallet import paths have no compatibility packages. No chain/state-format or HTTP wire-format migration is introduced.

PR/CI/main merge verification is recorded separately in Taskloom; this document makes no deployment claim. Optional Docker three-node acceptance was not run; real network integration and the production drill were run.
