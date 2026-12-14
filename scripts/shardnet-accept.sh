#!/usr/bin/env bash
# Shard 04 acceptance: VALIDATORS members (default 7) on one host, 2 s slots, real-signature transfers,
# sustained finalized TPS ≥ MIN_TPS, with probe (consistency, missed slots)
# running over the same period. Run from a GoChainKit checkout.
#
#   VALIDATORS=7 RATE=60 DURATION=660s WARMUP=60s MIN_TPS=50 scripts/shardnet-accept.sh <out dir>
#
# Members start before genesis (GENESIS_DELAY, default 150 s): with S2's
# consecutive heights a network started late must fill every missed slot.
# Reports land in <out dir>/reports: bench.json (finalized TPS, latency,
# backlog, failure rate), probe.json (missed slots, rotation, forks, state
# roots), resources.json (per-member CPU, RSS, network).
set -euo pipefail
OUT=${1:?out dir}
RATE=${RATE:-60}
DURATION=${DURATION:-660s}
WARMUP=${WARMUP:-60s}
SETTLE=${SETTLE:-30s}
MIN_TPS=${MIN_TPS:-50}
ACCOUNTS=${ACCOUNTS:-128}
VALIDATORS=${VALIDATORS:-7}
ROOT=$(pwd)
export SHARDNET_DIR=$OUT/net SHARDNET_BIN=$OUT/bin
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
mkdir -p "$OUT/reports"
COMMIT=$(git rev-parse --short HEAD)

scripts/shardnet.sh build
scripts/shardnet.sh init --validators "$VALIDATORS" --slot-seconds 2 --accounts "$ACCOUNTS" --genesis-delay "${GENESIS_DELAY:-150s}"
scripts/shardnet.sh start
trap 'scripts/shardnet.sh stop >/dev/null || true' EXIT
G=$(awk '/^genesisTime:/{print $2}' "$SHARDNET_DIR/platform.yaml")
sleep $(( G - $(date +%s) + 20 ))   # past genesis, first blocks
scripts/shardnet.sh status | tee "$OUT/reports/status-before.txt"

secs() { echo "${1%s}"; }
PROBE_FOR=$(( $(secs "$DURATION") + $(secs "$SETTLE") + 60 ))  # covers key loading too
scripts/shardnet.sh probe --duration "${PROBE_FOR}s" --report "$OUT/reports/probe.json" \
	>"$OUT/reports/probe.txt" 2>&1 &
PROBE=$!
if [ -x "$ROOT/scripts/shardnet-resources.py" ]; then
	(sleep 90; "$ROOT/scripts/shardnet-resources.py" "$SHARDNET_DIR/network.json" 300 10 "$OUT/reports/resources.json" \
		>"$OUT/reports/resources.txt" 2>&1) &
fi
set +e
"$SHARDNET_BIN/gochainkit-shard" bench --network "$SHARDNET_DIR/network.json" \
	--rate "$RATE" --accounts "$ACCOUNTS" --duration "$DURATION" --warmup "$WARMUP" --settle "$SETTLE" \
	--min-tps "$MIN_TPS" --commit "$COMMIT" --report "$OUT/reports/bench.json" 2>&1 | tee "$OUT/reports/bench.txt"
BENCH=${PIPESTATUS[0]}
wait "$PROBE"; PROBE_RC=$?
set -e
cat "$OUT/reports/probe.txt"
scripts/shardnet.sh status | tee "$OUT/reports/status-after.txt"
echo "bench exit $BENCH, probe exit $PROBE_RC"
[ "$BENCH" -eq 0 ]
