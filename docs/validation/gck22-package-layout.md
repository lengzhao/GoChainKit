# GCK-22 validation

Base: `72494e9221b752d4fc1b8175deec0eba7410351c` (GCK-21, PR #34).
Environment: macOS arm64, Go 1.26.1, `GOTOOLCHAIN=local`, writable `GOCACHE=/tmp/gck22-go-cache`.
Tests requiring ephemeral loopback listeners ran outside the filesystem/network sandbox, using temporary state. Existing services/data were not used.

Passed on the final source/configuration:

- `go build ./...`
- `go vet ./...`
- `go test -race -timeout 20m ./...` (59 tested packages, including `tests/integration`, PoA/PoW network tests, devnet generators, storage/recovery and every preset).
- `go test ./cmd/gochainkit -run '^TestAllPresetsRunAndReopen$' -count=1`
- `go test ./protocol/composed -run '^TestConfiguredModelsDeriveNetworkFromProtocol$' -count=1`
- `bash scripts/production-drill.sh`: `DRILL PASSED`; real temporary single-authority chain, admin/metrics/audit, online backup, restore, prune and format-4-to-5 migration; restored/migrated heads match source.
- gofmt and `git diff --check`.
- Static scan of every production `pluginkit.Register`: each kind equals or starts with its owning package path. No `plugins/` directory. Exactly 16 top-level directories contain Go code.

The new configured-model regression was first observed failing for all four models (missing network), then passed with network supplied only by the protocol. Its final form builds two protocols under one root, sharing the same configured factory, and checks distinct network-bound engines.

Independent review identified the remaining `protocol/composed-pow` naming exception; it is now `protocol/composed/pow-protocol` everywhere maintained. The complete race suite and production drill were rerun after that correction. No other material behavior defect was found.

This verifies local process/devnet generation and network integration. The optional Docker three-node acceptance script was not run; it operates a separate Docker environment and is not evidence supplied by these checks. No production deployment was performed.
