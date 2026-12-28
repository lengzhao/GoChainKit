#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
out=$PWD
root=$(cd ../../.. && pwd)
export GOOS=linux GOARCH="${GOARCH:-$(go env GOARCH)}" CGO_ENABLED=0
mkdir -p runtime/{runbin,scripts} explorer
(cd "$root" && go build -o "$out/runtime/runbin/" ./cmd/gochainkit{,-shard,-wallet} && go build -o "$out/explorer/gckweb" ./cmd/explorer)
"$root/../WalletKit/scripts/gck-spc.sh" build "$out/runtime/runbin/web"
cp "$root"/scripts/{shardnet.sh,shard_wire.py} runtime/scripts/
sed '/^  go build /d' "$root/scripts/gck-local.sh" > runtime/scripts/gck-local.sh
chmod +x runtime/scripts/gck-local.sh
cp "$root/cmd/explorer/Dockerfile" explorer/
