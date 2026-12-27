# Source v1 shardnet

GoChainKit v0.1.0 uses VM v0.2.0 from go.mod. Run from the repository root.
Use Go 1.27.3 and a local Docker daemon with the same architecture.
Set SHARDNET_DIR to a fresh directory for each new publication drill.
Use only local development keys.

```bash
set -eu
export GOWORK=off
go mod download
export SHARDNET_DIR="$(mktemp -d)/net"
export SHARDNET_BIN="$(dirname "$SHARDNET_DIR")/bin"
ctx=$(mktemp -d)
CGO_ENABLED=0 GOOS=linux go build -o "$ctx/worker" ./cmd/source-worker
docker build -f cmd/source-worker/Dockerfile -t gck-r2-worker "$ctx"
export GCK_WORKER=$(docker image inspect --format '{{.Id}}' gck-r2-worker)
export GOCHAINKIT_KEYSTORE_PASSWORD=development-only-change-me
net() { bash scripts/shardnet.sh "$@"; }
net build
net init --shards 2 --source --contracts --validators 3 --slot-seconds 2 --source-window 30 --api-port 38600 --p2p-port 39600
export SOURCE_NETWORK="$SHARDNET_DIR/network.json"
net start
trap 'net stop' EXIT
sleep 5
net status
go test -v -count=1 ./cmd/gochainkit-shard-test/checks -run TestSourceNetwork
net stop
net start
sleep 5
net status
SOURCE_RESTART=1 go test -v -count=1 ./cmd/gochainkit-shard-test/checks -run TestSourceNetwork
net stop
trap - EXIT
```

The first run signs a faucet publication and polls every member for Active
and a successful Read returning 1. The second run uses the same address
without sending another transaction. Cold nodes rebuild the package from
chain data and verify its proof. Allow time for Docker on each member.
Check /capabilities for source.compile, source.settle and source.load.
GET /v1/contracts/{address} reports the due height and canQuery.

## Source worker plugins

The account profile installs three roles per shard when sourceWindow is enabled.

| Role | Plugin | Dependency |
| --- | --- | --- |
| source-builder | shard/account/docker | GCK_WORKER and the compiler and runtime digests |
| source-builds | shard/account/buildqueue | builder → source-builder |
| sourcequeue | shard/account/sourcequeue | queue → source-builds |

The queue uses workers=1, maxRecords=4096, timeout=90s and retry=1s by default.
The source byte limit comes from the model. The node starts the queue before
ledger recovery and stops it after the ledger. Offline assembly starts no workers.
Profiles declare local role names in NodeParts.BeforeLedger and
NodeParts.CapabilitySources. The renderer scopes names for each shard.

To change the builder for both genesis and live nodes, set
[account.Assembly.SourceBuilder](../shard/account/profile.go) to install a
buildqueue.Builder or a chain of wrappers and return its unqualified role.
Preserve the supplied compiler and runtime profiles and the distinction between
source diagnostics and local failures. See the [external builder test](../shard/account/sourcequeue/plugin_test.go).
With the pinned image available, run `go test -count=1 ./shard -run '^TestSourceWorkerGraph$'`
to check the generated YAML, cold compilation and proof matching.

## Migration

Regenerate older source-enabled node YAML from the same manifest and preserve
local overrides, keys and ledger data. The old single sourcequeue configuration
does not include the new builder, queue dependencies or startup order. This
local wiring change alone does not require a new genesis.


Keep existing manifests and data directories unchanged. With no sourceWindow
the legacy contract runtime remains optional and no source worker is built.
For a new network --source selects contract/vm and contracts.sourceWindow
(default 30, override with --source-window N, N positive). Changing the window
changes the platform ID. Recreate genesis, node configs and signing domains
together. Never reuse the old ledger. The preset uses SHA256 of the UTF-8
labels gck/source/compiler/v1 and gck/source/runtime/v1. Distribute the same
trusted worker build to all validators. Its immutable local image ID must
be set during init and node startup. Assembly validates the reference format,
not Docker availability. An unavailable worker cannot decide Rejected or
move the deadline. Restore the worker before resuming validation.
The development queue has one worker and 4096 in-memory attempt slots.
It does not provide archival cache management.
