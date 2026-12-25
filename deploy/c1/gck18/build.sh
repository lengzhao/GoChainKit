#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
out=$PWD
root=$(cd ../../.. && pwd)
export GOOS=linux GOARCH="${GOARCH:-$(go env GOARCH)}" CGO_ENABLED=0
mkdir -p runtime/{runbin,scripts} explorer
(cd "$root" && go build -o "$out/runtime/runbin/" ./cmd/gochainkit{,-shard,-wallet} && go build -o "$out/explorer/c1web" ./cmd/explorer)
(cd "$root/../WalletKit/examples/c1" && go build -o "$out/runtime/runbin/web" .)
cp "$root"/scripts/{shardnet.sh,shard_wire.py} runtime/scripts/
sed '/^  go build /d' "$root/scripts/c1-local.sh" > runtime/scripts/c1-local.sh
chmod +x runtime/scripts/c1-local.sh
cp "$root/cmd/explorer/Dockerfile" explorer/
