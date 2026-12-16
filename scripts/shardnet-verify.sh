#!/usr/bin/env bash
# Acceptance run for one shard of a running shardnet (scripts/shardnet.sh):
#   1. steady: probe for STEADY (default 5m) under TX_RATE transfers/s;
#   2. restart drill: while probing, SIGKILL one member, restart it after
#      DOWN seconds, then SIGTERM another and restart it; the probe must see
#      both catch up, no fork and equal state roots.
# Reports: $SHARDNET_DIR/reports/{steady,restart}.json
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
NET="$ROOT/scripts/shardnet.sh"
DIR=${SHARDNET_DIR:-$ROOT/data/shardnet}
STEADY=${STEADY:-5m}
TX_RATE=${TX_RATE:-20}
DOWN=${DOWN:-30}
CRASH=${CRASH:-s1-v07}
STOP=${STOP:-s1-v13}
mkdir -p "$DIR/reports"

echo "== steady state: $STEADY at $TX_RATE tx/s"
"$NET" probe --duration "$STEADY" --tx-rate "$TX_RATE" --report "$DIR/reports/steady.json"

echo "== restart drill: kill -9 $CRASH, stop $STOP, ${DOWN}s down each"
# Each outage silences one member for about DOWN seconds; allow those slots.
"$NET" probe --duration $((4 * DOWN + 60))s --tx-rate "$TX_RATE" --max-miss-rate 0.05 \
	--report "$DIR/reports/restart.json" &
probe=$!
sleep 20
"$NET" kill "$CRASH"
sleep "$DOWN"
"$NET" start "$CRASH"
sleep "$DOWN"
"$NET" stop "$STOP"
sleep "$DOWN"
"$NET" start "$STOP"
wait "$probe"
echo "== reports in $DIR/reports"
