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

## Migration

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
