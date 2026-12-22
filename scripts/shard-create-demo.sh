#!/usr/bin/env bash
# Dynamic shard creation drill (docs/sharding/2026-12-16-architecture.md §4,
# 分片 12/16 根片管理合约与动态扩片). Starts a sharded network of SHARDS
# initial shards (default 1: root only) × VALIDATORS members, the last LOCALS
# of each shard verifying locally and the others fully (every shard in one
# process, the default), then creates CHILD = 2·PARENT:
#   1. signs a root transfer offline (not submitted yet) and records the root
#      chain binding (signing domain) and platform ID;
#   2. rejected creations: zero parent, overflowing parent, activation inside
#      the publicity period, a parent that does not exist, and (SHARDS > 1) a
#      request signed for and submitted to a non-root shard;
#   3. the root management contract registers CHILD (left child of PARENT);
#      a second request for CHILD is rejected as a duplicate;
#   4. `gochainkit-shard expand --rewrite` adopts the registry: platform ID
#      unchanged,
#      expansion listeners added to network.json, every graph rewritten;
#   5. every member restarts (root restart recovery): all root members serve
#      the same registry and the same chain binding; the transfer signed in
#      step 1 is accepted and confirmed after the restart;
#   6. CHILD starts at its activation slot; a PARENT -> CHILD transfer is
#      credited on the new chain by the neighbor protocol and tracked by the
#      gateway (local height = slot - activation), every existing chain still
#      producing;
#   7. (CONTRACTS=1) the same pingpong contract on PARENT and CHILD: a Ping on
#      PARENT executes Pong on CHILD, tracked per message by the gateway.
# The node API hides rejection reasons (422 only); the model tests
# (model/account management_test.go) assert each reason.
# Report: $DIR/reports/create-demo.json. Environment: DEMO_DIR, SHARDS (1),
# PARENT (1), VALIDATORS (4), LOCALS (0), CONTRACTS (0), PUBLICITY (15 slots),
# EXTRA (30 slots), DELAY_SECONDS (4), P2P_PORT/API_PORT, FOLLOW_P2P/FOLLOW_API, GATEWAY_LISTEN,
# KEEP=1 leaves the network running. 3 -> 4 with both verification modes and
# contracts: SHARDS=3 PARENT=2 LOCALS=1 CONTRACTS=1 EXTRA=90.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export PYTHONPATH="$ROOT/scripts${PYTHONPATH:+:$PYTHONPATH}"
DIR=${DEMO_DIR:-$(mktemp -d)/create-demo}
BIN="$DIR/bin"
NETDIR="$DIR/net"
VALIDATORS=${VALIDATORS:-4}
SHARDS=${SHARDS:-1}
PARENT=${PARENT:-1}
CHILD=$((2 * PARENT))
LOCALS=${LOCALS:-0}
CONTRACTS=${CONTRACTS:-0}
PUBLICITY=${PUBLICITY:-15}
EXTRA=${EXTRA:-30}
DELAY_SECONDS=${DELAY_SECONDS:-4}
GATEWAY_LISTEN=${GATEWAY_LISTEN:-127.0.0.1:28998}
GATEWAY="http://$GATEWAY_LISTEN"
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
export SHARDNET_DIR=$NETDIR SHARDNET_BIN=$BIN
NET="$ROOT/scripts/shardnet.sh"
SHARD="$BIN/gochainkit-shard"

[ -e "$DIR" ] && { echo "$DIR exists; remove it or set DEMO_DIR" >&2; exit 1; }
mkdir -p "$BIN" "$DIR/reports"
R="$DIR/reports"
steps=()
pass() { steps+=("{\"step\":\"$1\",\"status\":\"passed\"}"); echo "PASS $1"; }
die() { echo "FAIL $*" >&2; exit 1; }
cleanup() {
	[ "${KEEP:-0}" = 1 ] && { echo "network left running: SHARDNET_DIR=$NETDIR $NET stop"; return; }
	[ -n "${gw:-}" ] && kill "$gw" 2>/dev/null || true
	"$NET" stop >/dev/null 2>&1 || true
}
trap cleanup EXIT

field() { python3 -c 'import json,sys; v=json.load(sys.stdin)
for k in sys.argv[1].split("."): v=v[int(k)] if isinstance(v,list) else v[k]
print(v)' "$2" <<<"$1"; }
json_of() { curl -fsS --max-time 3 "$1"; }
root_api() { shard_api 1 "$1"; }
shard_api() { python3 -c 'import json,sys
ss=json.load(open(sys.argv[1]))["shards"]
sid=int(sys.argv[2])
nodes=next(s["nodes"] for s in ss if s["id"]==sid) or [f for s in ss for n in s["nodes"] for f in n.get("follow",[]) if f["shard"]==sid]
print(nodes[int(sys.argv[3])]["api"])' "$NETDIR/network.json" "$1" "$2"; }
members_of() { python3 -c 'import json,sys; s=[x for x in json.load(open(sys.argv[1]))["shards"] if x["id"]==int(sys.argv[2])][0]; print(len(s["nodes"]))' "$NETDIR/network.json" "$1"; }
row_of() { python3 -c 'import json,sys; print([r for r in json.load(sys.stdin) if r["shard"]==int(sys.argv[1])][0][sys.argv[2]])' "$1" "$2"; }
account_of() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["shards"][0]["faucet"]["accounts"][int(sys.argv[2])][sys.argv[3]])' "$NETDIR/network.json" "$1" "$2"; }
height() { json_of "$1/v1/chain/head" | python3 -c 'import json,sys,base64,shard_wire; print(shard_wire.view(base64.b64decode(json.load(sys.stdin)["data"]))["Header"]["Height"])'; }
chain_of() { json_of "$1/v1/node" | python3 -c 'import json,sys; print(json.load(sys.stdin)["protocol"]["version"])'; }
registry() { json_of "$1/v1/shards/registry" | python3 -c 'import json,sys; print(json.dumps(json.load(sys.stdin)["shards"], sort_keys=True))'; }
wait_height() { # api height timeout-seconds
	for _ in $(seq "$3"); do
		h=$(height "$1" 2>/dev/null || echo 0)
		[ "$h" -ge "$2" ] && return 0
		sleep 1
	done
	die "$1 did not reach height $2 (at ${h:-?})"
}
start_gateway() {
	[ -n "${gw:-}" ] && { kill "$gw" 2>/dev/null || true; wait "$gw" 2>/dev/null || true; }
	"$SHARD" gateway --network "$NETDIR/network.json" --listen "$GATEWAY_LISTEN" >>"$R/gateway.log" 2>&1 &
	gw=$!
	for _ in $(seq 100); do curl -fsS "$GATEWAY/v1/shards" >/dev/null 2>&1 && return; sleep 0.3; done
	die "gateway did not start"
}
KEYS="$NETDIR/faucet/keys"
wallet() {
	echo "\$ gochainkit-wallet account $*" >&2
	OUT=$("$BIN/gochainkit-wallet" account "$@" --api "$GATEWAY" --keystore "$KEYS")
	echo "$OUT"
}
create_fails() { # pattern args...
	local pattern=$1; shift
	echo "\$ gochainkit-shard create $*   # expected to fail" >&2
	if err=$("$SHARD" create --network "$NETDIR/network.json" --wait 0 "$@" 2>&1); then
		die "accepted: create $* -> $err"
	fi
	echo "  rejected: $err"
	grep -q -- "$pattern" <<<"$err" || die "unexpected error for create $*: $err"
}

echo "== build"
(cd "$ROOT" && go build -o "$BIN/" ./cmd/gochainkit ./cmd/gochainkit-shard ./cmd/gochainkit-wallet)

echo "== network: $SHARDS initial shard(s) x $VALIDATORS ($LOCALS local), neighbor delay ${DELAY_SECONDS}s, publicity $PUBLICITY slots, contracts $CONTRACTS"
extra_init=()
[ "$CONTRACTS" = 1 ] && extra_init+=(--contracts)
"$NET" init --shards "$SHARDS" --validators "$VALIDATORS" --local "$LOCALS" --accounts 2 --genesis-delay 6s --delay-seconds "$DELAY_SECONDS" \
	--publicity-slots "$PUBLICITY" --create-fee 1000 --p2p-port "${P2P_PORT:-29700}" --api-port "${API_PORT:-28700}" \
	--follow-p2p-port "${FOLLOW_P2P:-29600}" --follow-api-port "${FOLLOW_API:-28600}" ${extra_init[@]+"${extra_init[@]}"}
"$NET" start
API=$(root_api 0)
wait_height "$API" 3 120
for s in $(seq 1 "$SHARDS"); do wait_height "$(shard_api "$s" 0)" 3 120; done
start_gateway
PLATFORM=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["platformId"])' "$NETDIR/network.json")
CHAIN1=$(chain_of "$API")
A=$(account_of 0 key); AADDR=$(account_of 0 address)

echo; echo "== 1. a root transfer signed before the topology grows"
wallet platform --out "$DIR/platform-before.json" >/dev/null
wallet transfer --shard 1 --key "$A" --to "$AADDR" --amount 5 --offline --platform "$DIR/platform-before.json" --nonce 1 >"$DIR/presigned.json"
if [ "$PARENT" != 1 ]; then
	CHAINP=$(chain_of "$(shard_api "$PARENT" 0)")
	wallet transfer --shard "$PARENT" --key "$A" --to "$AADDR" --amount 6 --offline --platform "$DIR/platform-before.json" --nonce 1 >"$DIR/presigned-parent.json"
fi
pass "transfers signed offline under root chain $CHAIN1${CHAINP:+ and shard $PARENT chain $CHAINP}"

echo; echo "== 2. rejected creations"
create_fails "shard 0 has no children" --parent 0 --account 1
create_fails "overflow" --parent 9223372036854775808 --account 1
create_fails "422" --parent 1 --account 1 --activation "$(( $(height "$API") + 2 ))"
create_fails "422" --parent $((SHARDS + 2)) --account 1
nonroot=""
if [ "$SHARDS" -gt 1 ]; then
	create_fails "submit: 4[02][02]" --parent "$PARENT" --account 1 --extra-slots "$EXTRA" --shard 2
	nonroot="; a request signed for and sent to shard 2 rejected (root only)"
fi
pass "zero parent and depth-63 parent refused before signing; activation inside the publicity period and a parent that does not exist ($((SHARDS + 2))) rejected by the root pool (422)$nonroot"

echo; echo "== 3. root registers shard $CHILD (left child of $PARENT)"
"$SHARD" create --network "$NETDIR/network.json" --parent "$PARENT" --account 1 --extra-slots "$EXTRA" | tee "$R/create.txt"
ACT=$(sed -n 's/.*activation slot \([0-9]*\).*/\1/p' "$R/create.txt" | head -1)
[ -n "$ACT" ] || die "no activation slot"
REG=$(registry "$API")
echo "registry: $REG"
[ "$(field "$REG" 0.ID)" = "$CHILD" ] && [ "$(field "$REG" 0.Parent)" = "$PARENT" ] && [ "$(field "$REG" 0.Activation)" = "$ACT" ] && [ "$(field "$REG" 0.Burned)" = 1000 ] || die "registry content"
create_fails "422" --parent "$PARENT" --account 1 --extra-slots "$EXTRA"
pass "shard $CHILD registered on the root (activation slot $ACT, 1000 burned); duplicate rejected"

echo; echo "== 4. expand: adopt the registry"
# --rewrite: local-verification members do not follow the topology at run
# time (full nodes do, see shard-auto-activate-demo.sh); this drill restarts
# everyone with rewritten configs.
"$SHARD" expand --network "$NETDIR/network.json" --rewrite | tee "$R/expand.txt"
[ "$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["platformId"])' "$NETDIR/network.json")" = "$PLATFORM" ] || die "platform ID changed"
python3 - "$NETDIR/network.json" "$CHILD" "$LOCALS" >"$R/modes.txt" <<'PY' || die "verification modes after expand"
import json, sys
l = json.load(open(sys.argv[1])); child = int(sys.argv[2]); locals_ = int(sys.argv[3])
ids = sorted(s["id"] for s in l["shards"])
assert child in ids, ids
for s in l["shards"]:
    for i, n in enumerate(s["nodes"]):
        full = i < len(s["nodes"]) - locals_
        want = "full" if full else "local"
        assert n.get("verify") == want, (n["member"], n.get("verify"))
        follows = sorted(f["shard"] for f in n.get("follow", []))
        assert follows == ([x for x in ids if x != s["id"]] if full and len(ids) > 1 else []), (n["member"], follows)
        print(n["member"], want, follows)
PY
pass "registry adopted; platform ID $PLATFORM unchanged; full members of every shard now also execute shard $CHILD, parent members inherit signing duties; local members stay local"

echo; echo "== 5. restart every member (root recovery) before slot $ACT"
"$NET" stop
"$NET" start
for i in $(seq 0 $((VALIDATORS - 1))); do
	api=$(root_api "$i")
	for _ in $(seq 60); do curl -fsS "$api/v1/node" >/dev/null 2>&1 && break; sleep 1; done
	[ "$(chain_of "$api")" = "$CHAIN1" ] || die "root member $i chain binding changed"
	[ "$(registry "$api")" = "$REG" ] || die "root member $i registry differs after restart"
done
[ -z "${CHAINP:-}" ] || [ "$(chain_of "$(shard_api "$PARENT" 0)")" = "$CHAINP" ] || die "shard $PARENT chain binding changed"
NOW=$(height "$API")
[ "$NOW" -lt "$ACT" ] || die "restart finished after the activation slot ($NOW >= $ACT): raise EXTRA"
start_gateway
wallet submit --file "$DIR/presigned.json" --wait >"$R/presigned-receipt.json"
[ -z "${CHAINP:-}" ] || wallet submit --file "$DIR/presigned-parent.json" --wait >"$R/presigned-parent-receipt.json"
pass "all $VALIDATORS root members restarted with the same binding and registry; pre-growth signatures accepted"

echo; echo "== 6. shard $CHILD activates at slot $ACT"
API2=$(shard_api "$CHILD" 0)
wait_height "$API" $((ACT + 4)) $(( (ACT - NOW) * 2 + 60 ))
wait_height "$API2" 3 60
for i in $(seq 0 $(( $(members_of "$CHILD") - 1 ))); do wait_height "$(shard_api "$CHILD" "$i")" 3 60; done
wallet balance --all --key "$A" >"$R/balances-before.json"
wallet transfer --shard "$PARENT" --dst-shard "$CHILD" --key "$A" --to "$AADDR" --amount 50 --wait --timeout 2m --observe-timeout 3m >"$R/xtransfer.json"
wallet balance --all --key "$A" >"$R/balances-after.json"
[ "$(row_of "$CHILD" balance <"$R/balances-after.json")" = 50 ] || die "shard $CHILD credit"
X=$(cat "$R/xtransfer.json")
[ "$(field "$X" transfer.reached)" = True ] && [ "$(field "$X" transfer.status.status)" = credited ] && [ "$(( $(field "$X" transfer.status.hops.1.height) + ACT ))" -eq "$(field "$X" transfer.status.hops.1.slot)" ] || die "gateway tracking of the credit on shard $CHILD"
heights=""
for s in $(python3 -c 'import json,sys; print(" ".join(str(x["id"]) for x in json.load(open(sys.argv[1]))["shards"]))' "$NETDIR/network.json"); do
	for i in $(seq 0 $(( $(members_of "$s") - 1 ))); do heights+=" $s/$i:$(height "$(shard_api "$s" "$i")")"; done
done
echo "heights:$heights" | tee "$R/heights.txt"
pass "shard $CHILD producing (height $(height "$API2")); $PARENT -> $CHILD transfer of 50 credited on the new chain, tracked by the gateway at local height = slot - activation"

if [ "$CONTRACTS" = 1 ]; then
	echo; echo "== 7. adjacent contract call $PARENT -> $CHILD on the new chain"
	# A created shard starts without allocations: fund gas on CHILD from PARENT.
	wallet transfer --shard "$PARENT" --dst-shard "$CHILD" --key "$A" --to "$AADDR" --amount 100000000 --wait --timeout 2m --observe-timeout 3m >"$R/xfund.json"
	[ "$(field "$(cat "$R/xfund.json")" transfer.status.status)" = credited ] || die "gas funding of shard $CHILD"
	wallet compile --source "$ROOT/examples/contracts/pingpong.contract" --out "$DIR/pingpong.pkg" >/dev/null
	for s in "$PARENT" "$CHILD"; do
		OUT=$(wallet deploy --shard "$s" --key "$A" --package "$DIR/pingpong.pkg" --gas 15000000 --wait --timeout 5m)
		[ "$(field "$OUT" receipt.status)" = success ] || die "pingpong deploy on chain $s"
		PP=$(field "$OUT" submitted.contract)
	done
	OUT=$(wallet call --shard "$CHILD" --key "$A" --contract "$PP" --function Shard --gas 2000000 --result uint64 --wait --timeout 5m)
	[ "$(field "$OUT" receipt.result)" = "$CHILD" ] || die "crosschain.ShardID on chain $CHILD"
	# Exercise the activation offset in both the target and source outbox.
	check_ping() {
		local source=$1 target=$2 hop=$3 report=$4 OUT ping st M
		OUT=$(wallet call --shard "$source" --key "$A" --contract "$PP" --function Ping --arg "uint64:$target" --arg int64:11 --gas 2000000 --wait --timeout 5m)
		[ "$(field "$OUT" receipt.status)" = success ] || die "Ping on chain $source"
		ping=$(field "$OUT" submitted.id)
		for _ in $(seq 300); do
			curl -fsS "$GATEWAY/v1/messages/$source/$ping/0" >"$report" 2>/dev/null || true
			st=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("status",""))' "$report" 2>/dev/null || true)
			[ "$st" = success ] && break
			case "$st" in failed) die "message failed: $(cat "$report")" ;; esac
			sleep 1
		done
		M=$(cat "$report")
		[ "$(field "$M" status)" = success ] && [ "$(field "$M" dst)" = "$target" ] && [ "$(( $(field "$M" hops.$hop.height) + ACT ))" -eq "$(field "$M" hops.$hop.slot)" ] || die "gateway message tracking: $M"
		OUT=$(wallet call --shard "$target" --key "$A" --contract "$PP" --function Pongs --gas 2000000 --result int64 --wait --timeout 5m)
		[ "$(field "$OUT" receipt.result)" = 11 ] || die "chain $target did not execute Pong(11)"
		pass "Ping on chain $source executed Pong(11) on chain $target; gateway message query reports success at new shard local height $(field "$M" hops.$hop.height) (slot $(field "$M" hops.$hop.slot))"
	}
	check_ping "$PARENT" "$CHILD" 1 "$R/message.json"
	check_ping "$CHILD" "$PARENT" 0 "$R/reverse-message.json"
fi

if [ "${FULL_CHECK:-0}" = 1 ]; then
	python3 "$ROOT/scripts/shardnet-convergence.py" "$NETDIR/network.json" | tee "$R/convergence.txt"
	pass "all full replicas advanced finality and agreed on a new finalized block per shard"
fi

printf '{"platform":"%s","rootChain":"%s","shards":%s,"child":%s,"activation":%s,"steps":[%s]}\n' "$PLATFORM" "$CHAIN1" "$SHARDS" "$CHILD" "$ACT" "$(IFS=,; echo "${steps[*]}")" >"$R/create-demo.json"
echo "Create demo complete: $R/create-demo.json"
