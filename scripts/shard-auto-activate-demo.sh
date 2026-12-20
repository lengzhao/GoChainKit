#!/usr/bin/env bash
# Automatic shard activation drill (docs/sharding/root-management.md §3,
# 分片 P0-3). Full verification only: every node runs every shard. Starts a
# network of SHARDS initial shards (default 1: root only) × VALIDATORS
# members and, without restarting or reconfiguring any running node:
#   1. the root registers shard CHILD = 2·PARENT+1 (right child: sparse IDs);
#      every root node's GET /v1/shards/topology lists it only once its
#      registering root block is final on that node (sampled throughout);
#   2. member OFFLINE stops before the activation slot;
#   3. `gochainkit-shard expand` only configures the new members, which
#      start; the running nodes already execute CHILD on their expansion
#      ports, and the gateway routes to it after its next refresh;
#   4. CHILD produces from its activation slot; a PARENT -> CHILD transfer is
#      credited and tracked by the gateway; PARENT's links reference CHILD;
#   5. OFFLINE restarts after the activation slot and catches up on both
#      shards with the same topology;
#   6. (SECOND=1) CHILD registers its own right child GRANDCHILD =
#      2·CHILD+1, which the same running nodes start on the next expansion
#      ports;
#   7. every original node kept its process (PID) and kept producing; all
#      replicas agree on new finalized blocks of every shard
#      (shardnet-convergence.py) and report the same topology.
# Report: $DIR/reports/auto-activate.json. Environment: DEMO_DIR,
# SHARDS (1), PARENT (1), VALIDATORS (4), PUBLICITY (15 slots), EXTRA (20
# slots), DELAY_SECONDS (4),
# OFFLINE (s1-v03), SECOND (1), P2P_PORT/API_PORT, FOLLOW_P2P/FOLLOW_API,
# EXPAND_PORT, GATEWAY_LISTEN; KEEP=1 leaves the network running.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export PYTHONPATH="$ROOT/scripts${PYTHONPATH:+:$PYTHONPATH}"
DIR=${DEMO_DIR:-$(mktemp -d)/auto-activate}
BIN="$DIR/bin"
NETDIR="$DIR/net"
VALIDATORS=${VALIDATORS:-4}
PUBLICITY=${PUBLICITY:-15}
EXTRA=${EXTRA:-20}
DELAY_SECONDS=${DELAY_SECONDS:-4}
OFFLINE=${OFFLINE:-s1-v03}
SECOND=${SECOND:-1}
SHARDS=${SHARDS:-1}
PARENT=${PARENT:-1}
CHILD=$((2 * PARENT + 1))
GRANDCHILD=$((2 * CHILD + 1))
GATEWAY_LISTEN=${GATEWAY_LISTEN:-127.0.0.1:28997}
GATEWAY="http://$GATEWAY_LISTEN"
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
export SHARDNET_DIR=$NETDIR SHARDNET_BIN=$BIN
NET="$ROOT/scripts/shardnet.sh"
SHARD="$BIN/gochainkit-shard"

[ -e "$DIR" ] && { echo "$DIR exists; remove it or set DEMO_DIR" >&2; exit 1; }
mkdir -p "$BIN" "$DIR/reports"
R="$DIR/reports"
steps=()
completed=0
pass() { steps+=("{\"step\":\"$1\",\"status\":\"passed\"}"); echo "PASS $1"; }
die() { echo "FAIL $*" >&2; exit 1; }
cleanup() {
	[ -n "${sampler:-}" ] && kill "$sampler" 2>/dev/null || true
	[ "${KEEP:-0}" = 1 ] && { echo "network left running: SHARDNET_DIR=$NETDIR $NET stop"; return; }
	[ -n "${gw:-}" ] && kill "$gw" 2>/dev/null || true
	"$NET" stop >/dev/null 2>&1 || true
	[ "$completed" = 1 ] || echo "FAIL (incomplete run; logs in $NETDIR/nodes/*/node.log)" >&2
}
trap cleanup EXIT

field() { python3 -c 'import json,sys; v=json.load(sys.stdin)
for k in sys.argv[1].split("."): v=v[int(k)] if isinstance(v,list) else v[k]
print(v)' "$2" <<<"$1"; }
json_of() { curl -fsS --max-time 3 "$1"; }
shard_api() { python3 -c 'import json,sys; s=[x for x in json.load(open(sys.argv[1]))["shards"] if x["id"]==int(sys.argv[2])][0]; print(s["nodes"][int(sys.argv[3])]["api"])' "$NETDIR/network.json" "$1" "$2"; }
members_of() { python3 -c 'import json,sys; print(" ".join(n["member"] for s in json.load(open(sys.argv[1]))["shards"] if s["id"]==int(sys.argv[2]) for n in s["nodes"]))' "$NETDIR/network.json" "$1"; }
root_apis() { python3 -c 'import json,sys; print(" ".join(n["api"] for s in json.load(open(sys.argv[1]))["shards"] if s["id"]==1 for n in s["nodes"]))' "$NETDIR/network.json"; }
# root_of <member>: the API where the member's node serves the root chain,
# next to GET /v1/shards/topology.
root_of() { python3 -c 'import json,sys
for s in json.load(open(sys.argv[1]))["shards"]:
    for n in s["nodes"]:
        if n["member"]==sys.argv[2]: print(n["api"] if s["id"]==1 else [f["api"] for f in n["follow"] if f["shard"]==1][0])' "$NETDIR/network.json" "$1"; }
api_of() { python3 -c 'import json,sys; print([n["api"] for s in json.load(open(sys.argv[1]))["shards"] for n in s["nodes"] if n["member"]==sys.argv[2]][0])' "$NETDIR/network.json" "$1"; }
account_of() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["shards"][0]["faucet"]["accounts"][int(sys.argv[2])][sys.argv[3]])' "$NETDIR/network.json" "$1" "$2"; }
row_of() { python3 -c 'import json,sys; print([r for r in json.load(sys.stdin) if r["shard"]==int(sys.argv[1])][0][sys.argv[2]])' "$1" "$2"; }
height() { json_of "$1/v1/chain/head" | python3 -c 'import json,sys,base64,shard_wire; print(shard_wire.view(base64.b64decode(json.load(sys.stdin)["data"]))["Header"]["Height"])'; }
topology() { json_of "$1/v1/shards/topology"; }
pid_of() { cat "$NETDIR/nodes/$1/node.pid"; }
wait_height() { # api height timeout-seconds
	local h=0
	for _ in $(seq "$3"); do
		h=$(height "$1" 2>/dev/null || echo 0)
		[ "$h" -ge "$2" ] && return 0
		sleep 1
	done
	die "$1 did not reach height $2 (at ${h:-?})"
}
# served <api> <shard>: the API where the node behind api serves shard.
served() { topology "$1" | python3 -c 'import json,sys; v=json.load(sys.stdin); s=[x for x in v["shards"] if x["id"]==int(sys.argv[1])]; print("http://"+s[0]["api"] if s and s[0].get("api") else "")' "$2"; }
wait_served() { # api shard timeout -> prints URL
	local u=""
	for _ in $(seq "$3"); do
		u=$(served "$1" "$2" 2>/dev/null || true)
		[ -n "$u" ] && curl -fsS --max-time 2 "$u/v1/chain/head" >/dev/null 2>&1 && { echo "$u"; return 0; }
		sleep 1
	done
	die "$1 does not serve shard $2"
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
	"$BIN/gochainkit-wallet" account "$@" --api "$GATEWAY" --keystore "$KEYS"
}
# sample_topology <file>: every 0.5 s, each root node's head height,
# registry (head state) and adopted topology, one JSON line per node.
sample_topology() {
	local apis
	apis=$(root_apis)
	while :; do
		for a in $apis; do
			python3 - "$a" <<'PY' || true
import json, sys, time, urllib.request, base64
a = sys.argv[1]
def get(p):
    with urllib.request.urlopen(a + p, timeout=2) as r:
        return json.load(r)
try:
    reg = [s["ID"] for s in get("/v1/shards/registry")["shards"]]
    t = get("/v1/shards/topology")
    print(json.dumps({"t": time.time(), "api": a, "registry": reg, "rootFinal": t["rootFinal"], "horizon": t["horizon"],
                      "adopted": {str(s["id"]): s["registered"] for s in t["shards"] if s.get("registered") is not None}}), flush=True)
except Exception as e:
    pass
PY
		done
		sleep 0.5
	done
}

echo "== build"
(cd "$ROOT" && go build -o "$BIN/" ./cmd/gochainkit ./cmd/gochainkit-shard ./cmd/gochainkit-wallet)

echo "== network: $SHARDS initial shard(s) x $VALIDATORS full members, neighbor delay ${DELAY_SECONDS}s, publicity $PUBLICITY slots"
"$NET" init --shards "$SHARDS" --validators "$VALIDATORS" --accounts 2 --genesis-delay 6s --delay-seconds "$DELAY_SECONDS" \
	--publicity-slots "$PUBLICITY" --create-fee 1000 --p2p-port "${P2P_PORT:-29900}" --api-port "${API_PORT:-28900}" \
	--follow-p2p-port "${FOLLOW_P2P:-29950}" --follow-api-port "${FOLLOW_API:-28950}" \
	--expand-port "${EXPAND_PORT:-40000}"
"$NET" start
API=$(shard_api 1 0)
PAPI=$(shard_api "$PARENT" 0)
ORIGINAL=$(for s in $(seq 1 "$SHARDS"); do members_of "$s"; done | tr '\n' ' ')
for m in $ORIGINAL; do wait_height "$(api_of "$m")" 3 120; done
start_gateway
for m in $ORIGINAL; do pid_of "$m" >"$R/pid-$m"; done
A=$(account_of 0 key); AADDR=$(account_of 0 address)
sample_topology >"$R/topology-samples.jsonl" &
sampler=$!

echo; echo "== 1. root registers shard $CHILD; nodes adopt it from finalized root blocks only"
if out=$("$SHARD" create --network "$NETDIR/network.json" --wait 0 --parent "$PARENT" --right --account 1 --activation "$(( $(height "$API") + 2 ))" 2>&1); then
	die "activation inside the publicity period accepted: $out"
fi
grep -q 422 <<<"$out" || die "early activation: $out"
"$SHARD" create --network "$NETDIR/network.json" --parent "$PARENT" --right --account 1 --extra-slots "$EXTRA" | tee "$R/create.txt"
ACT=$(sed -n 's/.*activation slot \([0-9]*\).*/\1/p' "$R/create.txt" | head -1)
[ -n "$ACT" ] || die "no activation slot"
REG=$(json_of "$API/v1/shards/registry")
RSLOT=$(field "$REG" shards.0.Slot)
echo "registered at root slot $RSLOT, activation $ACT"
for a in $(root_apis); do
	for _ in $(seq 120); do topology "$a" | grep -q "\"id\":$CHILD," && break; sleep 0.5; done
	topology "$a" | grep -q "\"id\":$CHILD," || die "$a did not adopt shard $CHILD"
done
sleep 1
python3 - "$R/topology-samples.jsonl" "$CHILD" "$RSLOT" "$ACT" >"$R/finality-check.txt" <<'PY' || die "adoption before finality"
import json, sys
path, child, rslot, act = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
pending = adopted = 0
for line in open(path):
    s = json.loads(line)
    if child in s["adopted"]:
        adopted += 1
        assert s["rootFinal"] >= rslot, ("adopted before its root block was final", s)
        assert s["adopted"][child] == rslot, s
    elif int(child) in s["registry"]:
        pending += 1
        assert s["rootFinal"] < rslot, ("final but not adopted", s)
        assert s["horizon"] < act, ("horizon admits the activation slot before adoption", s)
print(f"samples: {pending} registered-but-not-final (not adopted, horizon below activation), {adopted} adopted (root final >= {rslot})")
PY
cat "$R/finality-check.txt"
pass "shard $CHILD (right child of $PARENT; IDs {$(seq 1 "$SHARDS" | paste -sd, -),$CHILD}) registered at root slot $RSLOT for slot $ACT; early activation rejected (422); every root node adopted it only from a finalized root block: $(cat "$R/finality-check.txt")"

echo; echo "== 2. $OFFLINE goes offline before slot $ACT"
"$NET" stop "$OFFLINE"
NOW=$(height "$API")
[ "$NOW" -lt "$ACT" ] || die "stopped after the activation slot ($NOW >= $ACT): raise EXTRA"
pass "$OFFLINE stopped at root height $NOW < $ACT"

echo; echo "== 3. configure and start only the new members"
"$SHARD" expand --network "$NETDIR/network.json" | tee "$R/expand.txt"
for m in $ORIGINAL; do
	[ "$m" = "$OFFLINE" ] && continue
	[ "$(pid_of "$m")" = "$(cat "$R/pid-$m")" ] || die "$m restarted"
done
"$NET" start $(members_of "$CHILD")
pass "expand wrote configs only for $(members_of "$CHILD"); running members untouched"

echo; echo "== 4. shard $CHILD activates at slot $ACT"
wait_height "$API" $((ACT + 2 * (DELAY_SECONDS / 2) + 4)) $(( (ACT - NOW) * 3 + 90 ))
for m in $(members_of "$CHILD"); do wait_height "$(api_of "$m")" 3 90; done
for m in $ORIGINAL; do
	[ "$m" = "$OFFLINE" ] && continue
	u=$(wait_served "$(root_of "$m")" "$CHILD" 60)
	echo "$m serves shard $CHILD at $u (height $(height "$u"))"
done
for _ in $(seq 30); do curl -fsS "$GATEWAY/v1/shards/$CHILD/chain/head" >/dev/null 2>&1 && break; sleep 1; done
curl -fsS "$GATEWAY/v1/shards/$CHILD/chain/head" >"$R/gateway-child-head.json" || die "gateway has no route to shard $CHILD"
# Parent links: PARENT's block at slot ACT+K references CHILD's genesis and
# later ones CHILD's blocks (header NeighborRefs[Right]).
python3 - "$PAPI" "$ACT" "$((DELAY_SECONDS / 2))" "$(height "$PAPI")" "$PARENT" "$(shard_api "$CHILD" 0)" "$CHILD" >"$R/links.txt" <<'PY' || die "shard $PARENT links to shard $CHILD"
import json, sys, base64, urllib.request, shard_wire
api, act, k, top, parent = sys.argv[1], int(sys.argv[2]), int(sys.argv[3]), int(sys.argv[4]), sys.argv[5]
child_api, child = sys.argv[6:]
def block_id(endpoint, shard, height):
    with urllib.request.urlopen(f"{endpoint}/v1/shards/{shard}/heights/{height}", timeout=5) as r:
        return json.load(r)["ids"][0]
for h in (act - 1, act, act + k, top - 1):
    bid = block_id(api, parent, h)
    with urllib.request.urlopen(f"{api}/v1/shards/{parent}/blocks/{bid}", timeout=5) as r:
        raw = json.load(r)["raw"]
    right = shard_wire.view(base64.b64decode(raw))["Header"]["NeighborRefs"][2]
    ref = base64.b64decode(right, validate=True)
    expected = bytes(32) if h < act + k else bytes.fromhex(block_id(child_api, child, h - act - k))
    print(h, "right reference:", ref.hex())
    if ref != expected:
        raise SystemExit(f"height {h}: expected {expected.hex()}, got {ref.hex()}")
PY
cat "$R/links.txt"
wallet balance --all --key "$A" >"$R/balances-before.json"
wallet transfer --shard "$PARENT" --dst-shard "$CHILD" --key "$A" --to "$AADDR" --amount 50 --wait --timeout 2m --observe-timeout 3m >"$R/xtransfer.json"
wallet balance --all --key "$A" >"$R/balances-after.json"
[ "$(row_of "$CHILD" balance <"$R/balances-after.json")" = 50 ] || die "shard $CHILD credit"
X=$(cat "$R/xtransfer.json")
[ "$(field "$X" transfer.status.status)" = credited ] && [ "$(( $(field "$X" transfer.status.hops.1.height) + ACT ))" -eq "$(field "$X" transfer.status.hops.1.slot)" ] || die "gateway tracking of the credit on shard $CHILD"
pass "shard $CHILD producing on its members and executed by every running node; shard $PARENT first references it at slot $((ACT + DELAY_SECONDS / 2)); gateway routes to it; $PARENT -> $CHILD transfer of 50 credited and tracked"

echo; echo "== 5. $OFFLINE restarts after the activation slot"
"$NET" start "$OFFLINE"
OAPI=$(api_of "$OFFLINE")
wait_height "$OAPI" "$(height "$API")" 180
OU=$(wait_served "$(root_of "$OFFLINE")" "$CHILD" 180)
wait_height "$OU" "$(( $(height "$(api_of "$(members_of "$CHILD" | cut -d' ' -f1)")") - 2 ))" 180
pass "$OFFLINE caught up on root ($(height "$OAPI")) and adopted shard $CHILD after restart (height $(height "$OU") at $OU)"

if [ "$SECOND" = 1 ]; then
	echo; echo "== 6. shard $CHILD registers its right child $GRANDCHILD"
	"$SHARD" create --network "$NETDIR/network.json" --parent "$CHILD" --right --account 1 --extra-slots "$EXTRA" | tee "$R/create2.txt"
	ACT2=$(sed -n 's/.*activation slot \([0-9]*\).*/\1/p' "$R/create2.txt" | head -1)
	"$SHARD" expand --network "$NETDIR/network.json" | tee "$R/expand2.txt"
	"$NET" start $(members_of "$GRANDCHILD")
	wait_height "$API" $((ACT2 + 2 * (DELAY_SECONDS / 2) + 4)) $(( PUBLICITY * 3 + EXTRA * 3 + 120 ))
	for m in $(members_of "$GRANDCHILD"); do wait_height "$(api_of "$m")" 3 90; done
	for m in $ORIGINAL; do
		u=$(wait_served "$(root_of "$m")" "$GRANDCHILD" 60)
		echo "$m serves shard $GRANDCHILD at $u (height $(height "$u"))"
	done
	pass "shard $GRANDCHILD (IDs {$(seq 1 "$SHARDS" | paste -sd, -),$CHILD,$GRANDCHILD}) activated at slot $ACT2 under a shard that was itself adopted at run time; second expansion port offset in use"
fi

echo; echo "== 7. no restarts, same topology, convergence"
for m in $ORIGINAL; do
	[ "$m" = "$OFFLINE" ] && continue
	[ "$(pid_of "$m")" = "$(cat "$R/pid-$m")" ] || die "$m restarted"
done
python3 - "$NETDIR/network.json" >"$R/topologies.txt" <<'PY' || die "topologies differ"
import json, sys, urllib.request
l = json.load(open(sys.argv[1]))
views = {}
for s in l["shards"]:
    for n in s["nodes"]:
        # The topology is served next to the node's root chain.
        api = n["api"] if s["id"] == 1 else [f["api"] for f in n["follow"] if f["shard"] == 1][0]
        with urllib.request.urlopen(api + "/v1/shards/topology", timeout=3) as r:
            v = json.load(r)
        views[n["member"]] = sorted((x["id"], x["activation"], x["genesis"], x.get("registered")) for x in v["shards"])
first = next(iter(views.values()))
for m, v in views.items():
    assert v == first, (m, v, first)
    print(m, v)
PY
cat "$R/topologies.txt"
python3 "$ROOT/scripts/shardnet-convergence.py" "$NETDIR/network.json" 120 | tee "$R/convergence.txt"
pass "original members kept their processes; $(wc -l <"$R/topologies.txt" | tr -d ' ') nodes report one topology; all replicas agree on new confirmed blocks for each shard"

completed=1
printf '{"shards":%s,"parent":%s,"child":%s,"activation":%s,"registeredSlot":%s,"steps":[%s]}\n' "$SHARDS" "$PARENT" "$CHILD" "$ACT" "$RSLOT" "$(IFS=,; echo "${steps[*]}")" >"$R/auto-activate.json"
echo "Auto-activation demo complete: $R/auto-activate.json"
