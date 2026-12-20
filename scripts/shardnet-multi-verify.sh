#!/usr/bin/env bash
# Multi-shard acceptance for a running shardnet with ≥ 2 shards (shard 08):
#   1. gateway: start `gochainkit-shard gateway` on $GATEWAY_LISTEN;
#   2. steady: probe every shard concurrently for STEADY under TX_RATE
#      transfers/s each (independent production, sync, state roots);
#   3. isolation: identities, data directories, misdirected transfer and query
#      (421), cross-shard replay, routed transfers through the gateway;
#   4. shard outage: stop every member of STOP_SHARD, rerun the isolation
#      checks with that shard down and probe the other shards under load;
#   5. recovery: restart STOP_SHARD and probe it.
# Reports: $SHARDNET_DIR/reports/multi-*.json
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
NET="$ROOT/scripts/shardnet.sh"
DIR=${SHARDNET_DIR:-$ROOT/data/shardnet}
BIN=${SHARDNET_BIN:-$(dirname "$DIR")/shardnet-bin}
STEADY=${STEADY:-3m}
OUTAGE=${OUTAGE:-2m}
TX_RATE=${TX_RATE:-10}
STOP_SHARD=${STOP_SHARD:-2}
GATEWAY_LISTEN=${GATEWAY_LISTEN:-127.0.0.1:28900}
GATEWAY="http://$GATEWAY_LISTEN"
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
R="$DIR/reports"
mkdir -p "$R"
failed=""
fail() { failed="$failed [$1]"; echo "!! $1 failed (continuing)"; }

shards=$(python3 -c 'import json,sys; print(len(json.load(open(sys.argv[1]))["shards"]))' "$DIR/network.json")
[ "$shards" -ge 2 ] || { echo "need ≥ 2 shards (init --shards 2)" >&2; exit 1; }
[[ "$STOP_SHARD" =~ ^[1-9][0-9]*$ ]] && [ "$STOP_SHARD" -le "$shards" ] || { echo "STOP_SHARD must be in 1..$shards" >&2; exit 1; }
members_of() { python3 -c 'import json,sys
print(" ".join(n["member"] for n in json.load(open(sys.argv[1]))["shards"][int(sys.argv[2])-1]["nodes"]))' "$DIR/network.json" "$1"; }

"$BIN/gochainkit-shard" gateway --network "$DIR/network.json" --listen "$GATEWAY_LISTEN" >"$R/gateway.log" 2>&1 &
gw=$!
trap 'kill $gw 2>/dev/null || true' EXIT
for _ in $(seq 50); do curl -fsS "$GATEWAY/v1/shards" >/dev/null 2>&1 && break; sleep 0.2; done

probe_all() { # duration label shards...
	local duration=$1 label=$2; shift 2
	local pids=() s
	for s in "$@"; do
		"$NET" probe --shard "$s" --duration "$duration" --tx-rate "$TX_RATE" --report "$R/multi-$label-s$s.json" >"$R/multi-$label-s$s.log" 2>&1 &
		pids+=($!)
	done
	local rc=0
	for p in "${pids[@]}"; do wait "$p" || rc=1; done
	for s in "$@"; do echo "-- shard $s ($label)"; tail -n 8 "$R/multi-$label-s$s.log"; done
	return $rc
}

all=$(seq 1 "$shards")
FROM=${FROM:-steady} # steady | outage: skip the earlier stages
if [ "$FROM" = steady ]; then
echo "== steady: $shards shards, $STEADY at $TX_RATE tx/s each"
probe_all "$STEADY" steady $all || fail "steady probe"

echo "== isolation checks (all shards up)"
"$BIN/gochainkit-shard-test" isolation --network "$DIR/network.json" --gateway "$GATEWAY" --report "$R/multi-isolation.json" || fail "isolation"

fi

echo "== outage: stopping every member of shard $STOP_SHARD"
# shellcheck disable=SC2046
"$NET" stop $(members_of "$STOP_SHARD") >/dev/null
others=$(for s in $all; do if [ "$s" != "$STOP_SHARD" ]; then echo "$s"; fi; done)
"$BIN/gochainkit-shard-test" isolation --network "$DIR/network.json" --gateway "$GATEWAY" --stopped "$STOP_SHARD" --report "$R/multi-isolation-outage.json" || fail "isolation with shard $STOP_SHARD down"
probe_all "$OUTAGE" outage $others || fail "outage probe"

echo "== recovery: restarting shard $STOP_SHARD"
# shellcheck disable=SC2046
"$NET" start $(members_of "$STOP_SHARD") >/dev/null
# Wait until the gateway sees the shard again before loading it.
for _ in $(seq 60); do
	curl -fsS "$GATEWAY/v1/shards" | python3 -c 'import json,sys; sys.exit(0 if json.load(sys.stdin)["shards"][int(sys.argv[1])-1]["reachable"] else 1)' "$STOP_SHARD" && break
	sleep 1
done
sleep 5
# The shard was silent for its outage: allow those slots in the first probe.
"$NET" probe --shard "$STOP_SHARD" --duration 90s --tx-rate "$TX_RATE" --max-miss-rate 1 --report "$R/multi-recovery-s$STOP_SHARD.json" >"$R/multi-recovery-s$STOP_SHARD.log" 2>&1 || fail "recovery probe"
tail -n 8 "$R/multi-recovery-s$STOP_SHARD.log"
echo "== reports in $R"
if [ -n "$failed" ]; then echo "FAILED:$failed"; exit 1; fi
echo "ALL PASS"
