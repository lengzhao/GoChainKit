#!/usr/bin/env bash
# Verification-mode drill (docs/sharding/2026-12-16-architecture.md §1, §6
# item 6) on one host: SHARDS × VALIDATORS members, the last LOCALS members of
# every shard verify locally against trusted full nodes, the rest execute
# every shard and sign only their own.
#
#   1. load: in-shard transfers on every shard plus cross-shard transfers
#      1 <-> 2 and 1 <-> 3 through the gateway;
#   2. modes check: every node executing a shard (its full and local
#      members, the other shards' full nodes) holds the same block and state
#      root at one height; every block is sealed by a member of its shard;
#      local nodes report confirmed trusted checks and no conflict;
#   3. full node outage: stop one full member (trusted by local nodes, if any) for
#      OUTAGE seconds under load; every other member keeps running and the
#      network keeps advancing; restart it, time its catch-up and check again;
#   4. catch-up: stop that member, wipe its chain databases (own shard and
#      followed shards; keys, vote lock and sealer slot stay), restart and time
#      it back to every shard's head (blocks/s, CPU);
#   5. final modes check.
#
# Reports: $DIR/reports/{modes-*.json,bench-*.json,summary.txt}.
# Environment: MODES_DIR (default data/modes), SHARDS (3), VALIDATORS (4),
# LOCALS (1), CROSS (1; 0 skips the cross-shard transfers), DELAY_SECONDS (10), RATE (tx/s per shard, 20), LOAD (seconds,
# 120), OUTAGE (60), port bases P2P_PORT/API_PORT/FOLLOW_P2P/FOLLOW_API,
# KEEP=1 leaves the network running.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
DIR=${MODES_DIR:-$ROOT/data/modes}
SHARDS=${SHARDS:-3}
VALIDATORS=${VALIDATORS:-4}
LOCALS=${LOCALS:-1}
RATE=${RATE:-20}
LOAD=${LOAD:-120}
OUTAGE=${OUTAGE:-60}
GATEWAY_LISTEN=${GATEWAY_LISTEN:-127.0.0.1:45999}
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
export SHARDNET_DIR=$DIR/net SHARDNET_BIN=$DIR/bin
NET="$ROOT/scripts/shardnet.sh"
BIN=$DIR/bin
R=$DIR/reports

[ -e "$DIR" ] && { echo "$DIR exists; remove it or set MODES_DIR" >&2; exit 1; }
mkdir -p "$BIN" "$R"
cleanup() {
	[ "${KEEP:-0}" = 1 ] && { echo "network left running: SHARDNET_DIR=$SHARDNET_DIR $NET stop"; return; }
	[ -n "${gw:-}" ] && kill "$gw" 2>/dev/null || true
	"$NET" stop >/dev/null 2>&1 || true
}
trap cleanup EXIT
say() { echo "== $(date +%T) $*" | tee -a "$R/summary.txt"; }
modes() { "$BIN/gochainkit-shard-test" modes --network "$SHARDNET_DIR/network.json" "$@" | tee -a "$R/summary.txt"; }
alive() { # every member process is running
	local dead
	dead=$("$NET" status | awk 'NR>1 && $2=="-" {print $1}')
	[ -z "$dead" ] || { say "FAIL members not running: $dead"; return 1; }
}
load() { # seconds
	for s in $(seq "$SHARDS"); do
		"$BIN/gochainkit-shard-test" bench --network "$SHARDNET_DIR/network.json" --shard "$s" --rate "$RATE" --accounts 6 \
			--duration "${1}s" --warmup 5s --settle 10s --report "$R/bench-$s-$2.json" >"$R/bench-$s-$2.log" 2>&1 &
	done
}

say "build"
(cd "$ROOT" && go build -o "$BIN/" ./cmd/gochainkit ./cmd/gochainkit-shard ./cmd/gochainkit-shard-test ./cmd/gochainkit-wallet)
say "network: $SHARDS shards × $VALIDATORS members ($LOCALS local per shard), D=${DELAY_SECONDS:-10}s"
"$NET" init --shards "$SHARDS" --validators "$VALIDATORS" --local "$LOCALS" --accounts 8 --genesis-delay 15s \
	--delay-seconds "${DELAY_SECONDS:-10}" --p2p-port "${P2P_PORT:-41600}" --api-port "${API_PORT:-42600}" \
	--follow-p2p-port "${FOLLOW_P2P:-43600}" --follow-api-port "${FOLLOW_API:-44600}" | tee -a "$R/summary.txt"
"$NET" start
"$BIN/gochainkit-shard" gateway --network "$SHARDNET_DIR/network.json" --listen "$GATEWAY_LISTEN" >"$R/gateway.log" 2>&1 &
gw=$!
sleep 40

if [ "${CROSS:-1}" = 1 ]; then cross=", cross-shard transfers"; else cross=", no cross-shard transfers (CROSS=0)"; fi
say "1. load: $RATE tx/s per shard for ${LOAD}s$cross"
load "$LOAD" 1
# account-007 is not a load sender (bench --accounts 6); the recipient is a
# fresh address, so its balance grows only by these transfers.
TO=$(printf 'ab%.0s' $(seq 32))
for pair in $([ "${CROSS:-1}" = 1 ] && echo 1:2 2:1 1:3 3:1); do
	src=${pair%:*} dst=${pair#*:}
	[ "$dst" -le "$SHARDS" ] && [ "$src" -le "$SHARDS" ] || continue
	out=$("$BIN/gochainkit-wallet" account transfer --api "http://$GATEWAY_LISTEN" --keystore "$SHARDNET_DIR/faucet/keys" \
		--shard "$src" --dst-shard "$dst" --key account-007 --to "$TO" --amount 1000 --wait)
	python3 -c 'import json,sys; r=json.load(sys.stdin); d=r["transfer"]["status"]; assert d["status"]=="credited" and d["amount"]=="1000" and d["messageID"]==r["submitted"]["messageID"], d; print("cross %s: +%s on shard %s" % (sys.argv[1], d["amount"], d["dst"]))' "$pair" <<<"$out" | tee -a "$R/summary.txt"
done
wait $(jobs -p | grep -v "^$gw$") 2>/dev/null || true
grep -h "^offered" "$R"/bench-*-1.log | tee -a "$R/summary.txt"

say "2. modes check"
alive
modes --report "$R/modes-1.json"

TRUSTED=$(python3 -c 'import json,sys
d=json.load(open(sys.argv[1]))
for s in d["shards"]:
    for n in s["nodes"]:
        if n.get("verify")=="full": print(n["member"]); raise SystemExit' "$SHARDNET_DIR/network.json")
say "3. full node $TRUSTED down for ${OUTAGE}s under load"
load "$OUTAGE" 2
"$NET" stop "$TRUSTED"
before=$("$NET" status | awk 'NR>1 && $3!="-" {print $1, $3}')
sleep "$OUTAGE"
after=$("$NET" status | awk 'NR>1 && $3!="-" {print $1, $3}')
wait $(jobs -p | grep -v "^$gw$") 2>/dev/null || true
python3 - "$before" "$after" <<'EOF' | tee -a "$R/summary.txt"
import sys
b = dict(l.split() for l in sys.argv[1].splitlines())
a = dict(l.split() for l in sys.argv[2].splitlines())
stuck = [m for m in a if int(a[m]) <= int(b.get(m, 0))]
print("advanced during outage:", {m: int(a[m]) - int(b.get(m, 0)) for m in sorted(a)})
if stuck:
    print("FAIL stuck members:", stuck); sys.exit(1)
EOF
dead=$("$NET" status | awk -v t="$TRUSTED" 'NR>1 && $2=="-" && $1!=t {print $1}')
[ -z "$dead" ] || { say "FAIL members exited during the outage: $dead"; exit 1; }
# The lagging full node restarts on its own databases and is timed back to
# every shard's head.
"$NET" start "$TRUSTED"
modes --catchup "$TRUSTED" --timeout 15m --report "$R/modes-2.json"
alive

say "4. catch-up: $TRUSTED restarts on empty chain databases"
"$NET" stop "$TRUSTED"
D=$(python3 -c 'import json,sys
d=json.load(open(sys.argv[1]))
print([n["directory"] for s in d["shards"] for n in s["nodes"] if n["member"]==sys.argv[2]][0])' "$SHARDNET_DIR/network.json" "$TRUSTED")
du -sh "$D"/chain.db "$D"/shards/*/chain.db | tee -a "$R/summary.txt"
rm -rf "$D"/chain.db "$D"/neighbor.db "$D"/shards
"$NET" start "$TRUSTED"
modes --catchup "$TRUSTED" --wiped --timeout 15m --report "$R/modes-3.json"

say "5. final modes check"
sleep 10
alive
modes --report "$R/modes-4.json"
say "PASS"
