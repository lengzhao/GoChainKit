# PluginKit main Implementation Plan

> **For agentic workers:** Use executing-plans inline; review the final changes independently.

**Goal:** Upgrade PluginKit to v0.2.1 and run GoChainKit through a configured main plugin.

**Architecture:** A custom app HostProfile delegates existing flags to a registered launcher. A main plugin runs the node and reports explicitly configured address providers. assembly uses PluginKit's strict decoder and supports both flat graphs and the legacy envelope.

**Tech Stack:** Go, PluginKit v0.2.1, YAML.

**Spec:** docs/superpowers/specs/2026-12-01-pluginkit-main-design.md (approved by user).

## Global Constraints

- Preserve --config, --run-for and the default presets/single.yaml.
- Keep node resource Start/Stop ownership in node/default.
- Deliver changes through a pull request against main; merging and deployment are outside this change.

## Review Focus

- Invalid arguments must not load or start business resources.
- Bounded runs and real signals must exit successfully without hiding business or cleanup failures.
- Address reporting must stop polling after readiness and must finish before releasing streams.
- Legacy generated configs must remain loadable; malformed and oversized documents must fail.
- Generated devnet and authority configs must run via the new main entry.

### Task 1: Dependency and configuration boundary

Files: go.mod, go.sum, assembly/config.go, assembly/config_test.go.
Interfaces: Decode(io.Reader) (Config, error), Load(context.Context, io.Reader) (core.Node, *build.Result, error).
- [x] Add flat-graph/legacy/strict-parser tests and observe failures.
- [x] Upgrade to v0.2.1; implement one strict decoder for both readers.
- [x] Run assembly tests.

### Task 2: Main and startup plugins

Files: plugins/application/*.go, plugins/startup/*.go, plugins/all/all.go, cmd/gochainkit/main.go.
Interfaces: application New(struct{}, Deps) returns a Runnable/InvocationReceiver; startup Profile() app.HostProfile and bootstrap Launcher.
- [x] Test bounded invocation, help, invalid arguments, failure propagation and address output before implementation.
- [x] Implement launcher with scoped RunMain; implement main with explicit node/address dependencies.
- [x] Replace host with app.Main(startup.Profile()); run targeted tests.

### Task 3: Config migration and acceptance

Files: presets/*.yaml, devnet/template.yaml, devnet/init.go, cmd/gochainkit-authority-init/main.go, tests/integration/api_test.go, README.md.
- [x] Verify generated configs contain and build main.
- [x] Convert shipped graphs and generated configs to flat main graphs; retain legacy reader support.
- [x] Run go test ./..., relevant race tests, and temporary-database bounded launch/reopen plus SIGTERM checks.
- [x] Review diff and record verification evidence.

## Execution evidence

- Related baseline tests passed before migration.
- Flat-graph tests failed against the previous envelope-only loader, then passed after Decode migration.
- New startup/main tests failed before implementation; generated-config tests failed on missing main before migration.
- Independent review found cancellation classification swallowing typed business errors and readiness output after node return. Both were reproduced with failing tests and fixed. Startup tests now use unique registry kinds so repeated runs also pass.
- `go test ./...`: passed after final fixes.
- `go test -race ./plugins/application ./plugins/startup ./assembly ./devnet ./cmd/gochainkit-authority-init`: passed.
- `go test ./plugins/application ./plugins/startup -count=2`: passed.
- `go vet ./...` and `git diff --check`: passed.
- Built binary: default config, bounded run/reopen, SIGINT, SIGTERM, help and invalid/missing-config exit codes, occupied-port failure propagation passed.
- All eight presets ran with temporary databases/keys and dynamic ports. Newly generated authority and devnet main graphs also ran; devnet host smoke substituted local ports and removed Docker DNS seeds.
- Implementation branch: codex/pluginkit-main.
