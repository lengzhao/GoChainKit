#!/usr/bin/env bash
# Fault injection alongside drill.sh (same OUT): late blocks and crash restart.
#   late blocks: slots LATE_FROM..LATE_TO, every 3 s SIGSTOP one root and one
#                child member for 2.5 s (its block arrives late or as a fill);
#   crash:       slot CRASH_AT SIGKILL CRASH_MEMBERS, restart at RESTART_AT.
# Usage: chaos.sh <repo> <out>   (start it right after drill.sh)
set -uo pipefail
REPO=$1; OUT=$2
LATE_FROM=${LATE_FROM:-30}; LATE_TO=${LATE_TO:-60}; LATE_MEMBERS=${LATE_MEMBERS:-"s0-v00 s1-v00"}
CRASH_AT=${CRASH_AT:-150}; RESTART_AT=${RESTART_AT:-170}; CRASH_MEMBERS=${CRASH_MEMBERS:-"s0-v06 s1-v06"}
export SHARDNET_DIR=$OUT/net SHARDNET_BIN=$OUT/bin GOCHAINKIT_KEYSTORE_PASSWORD=development-only-change-me
until [ -f "$OUT/net/platform.yaml" ]; do sleep 1; done
genesis=$(grep -m1 genesisTime "$OUT/net/platform.yaml" | awk '{print $2}')
at() { local s=$(( genesis + 2 * $1 - $(date +%s) )); [ "$s" -gt 0 ] && sleep "$s"; }
pid() { cat "$OUT/net/nodes/$1/node.pid" 2>/dev/null; }
at "$LATE_FROM"
echo "$(date +%T) late blocks start" >> "$OUT/events.log"
while [ $(( ( $(date +%s) - genesis ) / 2 )) -lt "$LATE_TO" ]; do
	for m in $LATE_MEMBERS; do p=$(pid "$m"); [ -n "$p" ] && kill -STOP "$p"; done
	sleep 2.5
	for m in $LATE_MEMBERS; do p=$(pid "$m"); [ -n "$p" ] && kill -CONT "$p"; done
	sleep 0.5
done
echo "$(date +%T) late blocks end" >> "$OUT/events.log"
at "$CRASH_AT"
echo "$(date +%T) crash $CRASH_MEMBERS" >> "$OUT/events.log"
(cd "$REPO" && scripts/shardnet.sh kill $CRASH_MEMBERS) >> "$OUT/chaos.log" 2>&1
at "$RESTART_AT"
echo "$(date +%T) restart $CRASH_MEMBERS" >> "$OUT/events.log"
(cd "$REPO" && scripts/shardnet.sh start $CRASH_MEMBERS) >> "$OUT/chaos.log" 2>&1
# The restarted members' mode, as loaded after the restart.
sleep 10
python3 "$(cd "$(dirname "$0")" && pwd)/mode.py" "$OUT/net/network.json" restart $CRASH_MEMBERS >> "$OUT/mode.log"
