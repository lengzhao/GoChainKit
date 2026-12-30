#!/usr/bin/env bash
# Fresh G07 sandbox only. Requires Docker with GCK_WORKER, Chrome and playwright-core.
set -euo pipefail
cd "$(dirname "$0")"
export GOWORK=off
GCK=${GCK:-$(cd ../.. && pwd)}
: "${GCK_WORKER:?set the pinned worker image ID}"
export WINDOW_BLOCKS=${WINDOW_BLOCKS:-30}
dir=$(mktemp -d)
echo "Test logs in $dir"
export SHARDNET_DIR="$dir/net" GOCHAINKIT_KEYSTORE_PASSWORD=local-pub-test
net="$GCK/scripts/shardnet.sh"
export SHARDNET_BIN=${SHARDNET_BIN:-"$dir/bin"}
go build -o "$dir/wallet" .
"$net" init --shards 1 --validators 3 --accounts 2 --contracts --slot-seconds 1 --source --source-window "$WINDOW_BLOCKS" --api-port 39700 --p2p-port 39800 --genesis-delay 6s
cleanup(){
  if [[ -n ${wallet:-} ]]; then kill "$wallet" || true; fi
  if [[ -n ${gateway:-} ]]; then kill "$gateway" || true; fi
  "$net" stop
}
trap cleanup EXIT
"$net" start
"$SHARDNET_BIN/gochainkit-shard" gateway --network "$SHARDNET_DIR/network.json" --listen 127.0.0.1:39750 >"$dir/gateway.log" 2>&1 &
gateway=$!
cat > "$dir/config.json" <<JSON
{"gateway":"http://127.0.0.1:39750","keystore":"$SHARDNET_DIR/faucet/keys","key":"account-000","passwordEnv":"GOCHAINKIT_KEYSTORE_PASSWORD"}
JSON
sleep 8
kill -0 "$gateway"
"$dir/wallet" -config "$dir/config.json" -addr localhost:39751 -origin http://localhost:39751 >"$dir/wallet.log" 2>&1 &
wallet=$!
curl -fsS --retry 15 --retry-delay 1 --retry-connrefused http://localhost:39751/api/state -o /dev/null
kill -0 "$wallet"
node "${FLOW:-publication}.cjs"
