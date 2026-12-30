#!/usr/bin/env bash
# Runs the HTTP wallet/SPC flow against two real local shards. Authenticator
# assertions are software-generated; this does not prove native dialog display.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
DIR=${DIR:-$(mktemp -d "${TMPDIR:-/tmp}/walletkit-localhost.XXXXXX")}
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
export SHARDNET_DIR="$DIR/net" SHARDNET_BIN="$DIR/bin"
mkdir -p "$DIR/bin"
GOCHAINKIT_SRC=${GOCHAINKIT_SRC:-$ROOT}
NET="$GOCHAINKIT_SRC/scripts/shardnet.sh"
cleanup() {
 [ "${KEEP:-0}" = 1 ] && { echo "network kept in $DIR; stop via SHARDNET_DIR and SHARDNET_BIN with shardnet.sh stop; gateway PID ${gw:-none}"; return; }
 [ -n "${gw:-}" ] && kill "$gw" 2>/dev/null || true
 bash "$NET" stop >/dev/null 2>&1 || true
}
trap cleanup EXIT
(cd "$GOCHAINKIT_SRC" && go build -o "$DIR/bin/" ./cmd/gochainkit ./cmd/gochainkit-shard)
bash "$NET" init --shards 2 --validators 1 --accounts 2 --genesis-delay 6s --delay-seconds 4 \
 --fee 1:1 --fee 2:2 --follow-api-port "${FOLLOW_API_PORT:-50100}" --follow-p2p-port "${FOLLOW_P2P_PORT:-51100}" --p2p-port "${P2P_PORT:-48300}" --api-port "${API_PORT:-48100}"
bash "$NET" start
BASE="http://127.0.0.1:${GATEWAY_PORT:-48999}"
nohup "$DIR/bin/gochainkit-shard" gateway --network "$DIR/net/network.json" --listen "127.0.0.1:${GATEWAY_PORT:-48999}" >"$DIR/gateway.log" 2>&1 &
gw=$!
ready=0
for _ in $(seq 150); do
 if body=$(curl -fsS "$BASE/v1/shards" 2>/dev/null) && [[ "$body" == *'"reachable":true'* && "$body" != *'"reachable":false'* ]]; then ready=1; break; fi
 sleep 0.3
done
[ "$ready" = 1 ] || { echo "gateway not ready" >&2; exit 1; }
python3 - "$DIR" "$BASE" <<'PY'
import json,sys,os
folder,base=sys.argv[1:]
with open(folder+'/wallet.json','w') as f: json.dump(dict(gateway=base,keystore=folder+'/net/faucet/keys',key='account-000',passwordEnv='GOCHAINKIT_KEYSTORE_PASSWORD'),f,indent=2)
PY
(cd "$ROOT/examples/passkey" && WALLETKIT_LOCALHOST_CONFIG="$DIR/wallet.json" WALLETKIT_LOCALHOST_NETWORK="$DIR/net/network.json" go test -run TestOnlineLiveWallet -count=1 -v .) >"$DIR/test.log" 2>&1 || { cat "$DIR/test.log"; exit 1; }
sed -n 's/.*EVIDENCE //p' "$DIR/test.log" >"$DIR/evidence.jsonl"
cat "$DIR/test.log"
echo "Evidence: $DIR/evidence.jsonl; wallet config: $DIR/wallet.json"
if [ "${BROWSER:-0}" = 1 ]; then
 CONFIG="$DIR/wallet.json" DIR="$DIR/browser" bash "$ROOT/scripts/localhost-wallet-browser.sh"
fi
