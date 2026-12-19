#!/usr/bin/env bash
# New-shard bootstrap drill (分片 P0-4, validator-election.md「新片启动与跨片
# 登记」). Full verification; 2 s slots, K = 2; elections TERM slots (default
# 80), 2 seats, 10 coin bond, 1 coin reward, 5% trial absence penalty.
#   1. a root-only network (4 members) registers shard CHILD = 3 (right
#      child of the root) through the management contract; every running
#      node adopts it from finalized root blocks and executes it from its
#      activation slot (P0-3). Its genesis members are never started: CHILD
#      produces only empty blocks;
#   2. two fresh keys (keygen, in no manifest) get full-verification nodes for
#      CHILD (P0-1) and sync it while it is empty;
#   3. the root funds CHILD by a cross-shard transfer (empty blocks credit it);
#   4. before the term-1 midpoint only nc1 registers, from the root, with the
#      member key's consent (P0-2) — plus a wrong bond that must come back
#      as a CHILD balance: term 1 locks "insufficient", the genesis set stays;
#   5. nc2 registers and receives a cross-shard vote; term 2 locks {nc2,nc1}
#      at its midpoint — all of it executed by empty blocks;
#   6. from the term-2 boundary the new keys sign normal blocks (none before),
#      a local CHILD transaction lands in one of them, and nc1 restarts inside
#      its term and keeps signing;
#   7. every node holds the same election state at one block; every replica
#      of both shards agrees on new finalized blocks; supply is conserved.
# Report: $DIR/reports/bootstrap-drill.json. KEEP=1 leaves the network up.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
DIR=${DRILL_DIR:-$ROOT/data/bootstrap-drill}
BIN="$DIR/bin"
NETDIR="$DIR/net"
TERM_SLOTS=${TERM_SLOTS:-80}
PUBLICITY=${PUBLICITY:-15}
EXTRA=${EXTRA:-10}
P2P=${P2P_PORT:-31100}
API=${API_PORT:-30100}
GATEWAY_LISTEN=${GATEWAY_LISTEN:-127.0.0.1:30998}
GATEWAY="http://$GATEWAY_LISTEN"
CHILD=3
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
export SHARDNET_DIR=$NETDIR SHARDNET_BIN=$BIN
NET="$ROOT/scripts/shardnet.sh"
SHARD="$BIN/gochainkit-shard"
COIN=1000000000000000000

[ -e "$DIR" ] && { echo "$DIR exists; remove it or set DRILL_DIR" >&2; exit 1; }
mkdir -p "$BIN" "$DIR/reports"
R="$DIR/reports"
steps=()
completed=0
pass() { steps+=("$(python3 -c 'import json,sys; print(json.dumps({"step":sys.argv[1],"status":"passed","detail":sys.argv[2]}))' "$1" "${2:-}")"); echo "PASS $1 ${2:-}"; }
die() { echo "FAIL $*" >&2; exit 1; }
stop_pid() { # pidfile
	[ -f "$1" ] || return 0
	local p; p=$(cat "$1")
	kill "$p" 2>/dev/null || true
	for _ in $(seq 100); do kill -0 "$p" 2>/dev/null || break; sleep 0.1; done
	kill -KILL "$p" 2>/dev/null || true
	rm -f "$1"
}
cleanup() {
	if [ "${KEEP:-0}" = 1 ]; then echo "network left running: SHARDNET_DIR=$NETDIR $NET stop; kill \$(cat $DIR/nc*/node.pid)"; return; fi
	[ -n "${gw:-}" ] && kill "$gw" 2>/dev/null || true
	for n in nc1 nc2; do stop_pid "$DIR/$n/node.pid"; done
	"$NET" stop >/dev/null 2>&1 || true
	[ "$completed" = 1 ] || echo "FAIL (incomplete run; logs in $NETDIR/nodes/*/node.log, $DIR/nc*/node.log)" >&2
}
trap cleanup EXIT

j() { python3 -c 'import json,sys; v=json.load(sys.stdin)
for k in sys.argv[1].split("."): v=v[int(k)] if isinstance(v,list) else v[k]
print(json.dumps(v) if isinstance(v,(dict,list)) else v)' "$1"; }
root_apis() { python3 -c 'import json,sys; print(" ".join(n["api"] for s in json.load(open(sys.argv[1]))["shards"] if s["id"]==1 for n in s["nodes"]))' "$NETDIR/network.json"; }
# child_apis: where the running root members execute CHILD (expansion ports).
child_apis() { python3 -c 'import json,sys
for s in json.load(open(sys.argv[1]))["shards"]:
    for n in s["nodes"]:
        for f in n.get("follow") or []:
            if f["shard"]==int(sys.argv[2]): print(f["api"])' "$NETDIR/network.json" "$CHILD"; }
child_seeds() { python3 -c 'import json,sys
for s in json.load(open(sys.argv[1]))["shards"]:
    for n in s["nodes"]:
        for f in n.get("follow") or []:
            if f["shard"]==int(sys.argv[2]): print(f["p2p"]+"/p2p/"+n["peerId"])' "$NETDIR/network.json" "$CHILD"; }
root_seeds() { python3 -c 'import json,sys
for s in json.load(open(sys.argv[1]))["shards"]:
    if s["id"]==1:
        for n in s["nodes"]: print(n["p2p"]+"/p2p/"+n["peerId"])' "$NETDIR/network.json"; }
account_of() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["shards"][0]["faucet"]["accounts"][int(sys.argv[2])][sys.argv[3]])' "$NETDIR/network.json" "$1" "$2"; }
head_of() { curl -fsS --max-time 3 "$1/v1/chain/head" | python3 -c 'import json,sys,base64; r=json.load(sys.stdin); print(json.loads(base64.b64decode(r["data"]))["Header"]["Height"], r["id"])'; }
height_at() { head_of "$1" | cut -d' ' -f1; }
wait_at() { # api height timeout
	local h=0
	for _ in $(seq "$3"); do h=$(height_at "$1" 2>/dev/null || echo 0); [ "$h" -ge "$2" ] && return 0; sleep 1; done
	die "$1 did not reach height $2 (at $h)"
}
start_gateway() {
	[ -n "${gw:-}" ] && { kill "$gw" 2>/dev/null || true; wait "$gw" 2>/dev/null || true; }
	"$SHARD" gateway --network "$NETDIR/network.json" --listen "$GATEWAY_LISTEN" >>"$R/gateway.log" 2>&1 &
	gw=$!
	for _ in $(seq 100); do curl -fsS "$GATEWAY/v1/shards" >/dev/null 2>&1 && return; sleep 0.3; done
	die "gateway did not start"
}
start_node() { nohup "$BIN/gochainkit" --config "$1/node.yaml" >>"$1/node.log" 2>&1 & echo $! >"$1/node.pid"; }
KEYS="$NETDIR/faucet/keys"
wallet() { echo "\$ gochainkit-wallet account $*" >>"$R/commands.log"; "$BIN/gochainkit-wallet" account "$@" --api "$GATEWAY" --keystore "$KEYS"; }
hexkey() { python3 -c 'import json,sys,base64; print(base64.b64decode(json.load(open(sys.argv[1]))["key"]["bytes"]).hex())' "$1"; }

echo "== build"
(cd "$ROOT" && go build -o "$BIN/" ./cmd/gochainkit ./cmd/gochainkit-shard ./cmd/gochainkit-wallet)

echo "== 1. root-only network, register shard $CHILD"
"$NET" init --shards 1 --validators 4 --accounts 4 --balance 1000coin --genesis-delay 8s --slot-seconds 2 --delay-seconds 4 \
	--publicity-slots "$PUBLICITY" --create-fee 1000 --p2p-port "$P2P" --api-port "$API" \
	--follow-p2p-port $((P2P + 500)) --follow-api-port $((API + 500)) --expand-port $((P2P + 2000)) \
	--election "$TERM_SLOTS:2:10coin:10coin:1coin" --absence-ppm 50000 >"$R/init.log"
"$NET" start >/dev/null
RAPI=$(root_apis | cut -d' ' -f1)
for a in $(root_apis); do wait_at "$a" 3 120; done
"$NET" status | awk 'NR>1 && $1 ~ /^s1-/{print $1, $2}' >"$R/pids-before.txt"
start_gateway
"$SHARD" create --network "$NETDIR/network.json" --parent 1 --right --account 3 --extra-slots "$EXTRA" >"$R/create.txt" 2>&1 || die "create: $(cat "$R/create.txt")"
ACT=$(sed -n 's/.*activation slot \([0-9]*\).*/\1/p' "$R/create.txt" | head -1)
[ -n "$ACT" ] || die "no activation slot: $(cat "$R/create.txt")"
"$SHARD" expand --network "$NETDIR/network.json" >"$R/expand.txt" 2>&1 || die "expand: $(cat "$R/expand.txt")"
# The genesis members of CHILD from the registration are NOT started.
GENESIS_MEMBERS=$(python3 -c 'import json,sys; print(" ".join(n["member"] for s in json.load(open(sys.argv[1]))["shards"] if s["id"]==int(sys.argv[2]) for n in s["nodes"]))' "$NETDIR/network.json" "$CHILD")
pass create "shard $CHILD registered for slot $ACT, adopted (expand), genesis members [$GENESIS_MEMBERS] never started"

echo "== 2. newcomer keys and nodes"
for n in nc1 nc2; do
	"$SHARD" keygen --dir "$DIR/$n" >"$R/$n-key.json"
	grep -q "$(python3 -c 'import base64,sys; print(base64.b64encode(bytes.fromhex(sys.argv[1])).decode())' "$(hexkey "$R/$n-key.json")")" "$NETDIR/platform.yaml" && die "$n key in manifest"
done
config_node() { # name index [extra config args]
	local args=() off=$((90 + $2)) name=$1
	shift 2
	args+=("$@")
	while read -r s; do args+=(--seed "$s"); done < <(child_seeds)
	while read -r s; do args+=(--follow-seed "1=$s"); done < <(root_seeds)
	"$SHARD" config --manifest "$NETDIR/platform.yaml" --shard "$CHILD" --member "$name" --dir "$DIR/$name" \
		--p2p "/ip4/127.0.0.1/tcp/$((P2P + off))" --api "127.0.0.1:$((API + off))" \
		--follow "1=/ip4/127.0.0.1/tcp/$((P2P + 600 + off)),127.0.0.1:$((API + 600 + off))" "${args[@]}"
}
config_node nc1 1 >"$R/nc1-config.log" 2>&1 || die "nc1 config: $(cat "$R/nc1-config.log")"
# Candidates of one shard peer with each other, as genesis members do;
# PEER=0 leaves them to the full nodes' relay voters only.
peer_args=()
if [ "${PEER:-1}" = 1 ]; then
	NC1_PEER=$(sed -n 's/.*"peerId": *"\([^"]*\)".*/\1/p' "$R/nc1-key.json" | head -1)
	[ -n "$NC1_PEER" ] || NC1_PEER=$(grep -o '12D3Koo[A-Za-z0-9]*' "$R/nc1-config.log" | head -1)
	[ -n "$NC1_PEER" ] || die "no nc1 peer ID in $R/nc1-key.json / nc1-config.log"
	peer_args=(--seed "/ip4/127.0.0.1/tcp/$((P2P + 91))/p2p/$NC1_PEER")
fi
config_node nc2 2 "${peer_args[@]}" >"$R/nc2-config.log" 2>&1 || die "nc2 config: $(cat "$R/nc2-config.log")"
NC1="http://127.0.0.1:$((API + 91))"; NC2="http://127.0.0.1:$((API + 92))"
start_node "$DIR/nc1"; start_node "$DIR/nc2"
CAPI=$(child_apis | head -1)
for a in $(child_apis); do
	for _ in $(seq 240); do head_of "$a" >/dev/null 2>&1 && break; sleep 1; done
done
wait_at "$CAPI" 2 240
wait_at "$NC1" 2 240; wait_at "$NC2" 2 240
pass newcomers "nc1/nc2 keys outside the manifest; full-verification nodes for shard $CHILD sync it from the root members' expansion ports"

# CHILD's local height h executes at root slot ACT + h.
mid=$((TERM_SLOTS / 2))
election() { curl -fsS "$1/v1/election$2"; }
candidates() { election "$CAPI" "" | python3 -c 'import json,sys; print(",".join(sorted(c["member"]["ID"] for c in json.load(sys.stdin)["election"]["candidates"])))'; }
child_balance() { curl -fsS "$CAPI/v1/accounts/$1" | j balance; }

echo "== 3. the root funds shard $CHILD"
A0=$(account_of 0 address); A1=$(account_of 1 address); A2=$(account_of 2 address)
wallet transfer --shard 1 --dst-shard "$CHILD" --key account-000 --to "$A0" --amount 5coin --wait --timeout 2m --observe-timeout 3m >"$R/fund.json"
for _ in $(seq 60); do [ "$(child_balance "$A0" 2>/dev/null || echo 0)" = "$((5 * COIN))" ] && break; sleep 1; done
[ "$(child_balance "$A0")" = "$((5 * COIN))" ] || die "funding not credited on shard $CHILD"
pass fund "5 coin root -> shard $CHILD credited while shard $CHILD produced only empty blocks"

echo "== 4. term 1: one registration only"
wallet candidate --shard 1 --dst-shard "$CHILD" --key account-002 --member-id nc2 --member-keystore "$DIR/nc2/keys" --amount 9coin --wait >"$R/candidate-bad.json" 2>&1 &
p1=$!
wallet candidate --shard 1 --dst-shard "$CHILD" --key account-001 --member-id nc1 --member-keystore "$DIR/nc1/keys" --amount 10coin --wait >"$R/candidate-nc1.json" 2>&1 &
p2=$!
wait "$p1" || die "9 coin send: $(cat "$R/candidate-bad.json")"
wait "$p2" || die "nc1 registration: $(cat "$R/candidate-nc1.json")"
for _ in $(seq 60); do [ "$(candidates)" = nc1 ] && break; sleep 1; done
[ "$(candidates)" = nc1 ] || die "candidates on $CHILD: $(candidates)"
for _ in $(seq 30); do [ "$(child_balance "$A2" 2>/dev/null || echo 0)" = "$((9 * COIN))" ] && break; sleep 1; done
[ "$(child_balance "$A2")" = "$((9 * COIN))" ] || die "9 coin bond not credited back on $CHILD"
H=$(height_at "$CAPI")
[ "$H" -lt "$mid" ] || die "registration reached height $H >= $mid; raise TERM"
wait_at "$CAPI" $((mid + 1)) 300
t1=$(election "$CAPI" /terms/1); echo "$t1" >"$R/term1.json"
[ "$(j term.status <<<"$t1")" = insufficient ] || die "term 1: $t1"
pass term1-insufficient "nc1 registered from the root at child height ≤$H (bond 10 coin); 9 coin bond credited back as a shard-$CHILD balance; term 1 locked at $mid: insufficient, genesis set continues"

echo "== 5. term 2: nc2 and a cross-shard vote"
wallet candidate --shard 1 --dst-shard "$CHILD" --key account-002 --member-id nc2 --member-keystore "$DIR/nc2/keys" --amount 10coin --wait >"$R/candidate-nc2.json" 2>&1 || die "nc2: $(cat "$R/candidate-nc2.json")"
wallet delegate --shard 1 --dst-shard "$CHILD" --key account-000 --candidate "$A2" --amount 3coin --wait >"$R/vote-nc2.json" 2>&1 || die "vote: $(cat "$R/vote-nc2.json")"
for _ in $(seq 60); do [ "$(candidates)" = nc1,nc2 ] && break; sleep 1; done
[ "$(candidates)" = nc1,nc2 ] || die "candidates: $(candidates)"
H=$(height_at "$CAPI")
[ "$H" -lt $((TERM_SLOTS + mid)) ] || die "term-2 registrations after its lock"
wait_at "$CAPI" $((TERM_SLOTS + mid + 1)) 400
t2=$(election "$CAPI" /terms/2); echo "$t2" >"$R/term2.json"
m2=$(python3 -c 'import json,sys; print(",".join(r["member"]["ID"] for r in json.load(sys.stdin)["term"]["members"]))' <<<"$t2")
[ "$(j term.status <<<"$t2")" = elected ] && [ "$m2" = nc2,nc1 ] || die "term 2: $t2"
pass term2-lock "nc2 registered, 3 coin cross-shard vote; term 2 locked at $((TERM_SLOTS + mid)): $m2 (start $((2 * TERM_SLOTS)))"

echo "== 6. the new keys produce from height $((2 * TERM_SLOTS))"
START=$((2 * TERM_SLOTS))
wait_at "$CAPI" $((START + 8)) 300
# producers API FROM TO: "height producer|- blockID" of CHILD's canonical blocks.
producers() {
	python3 - "$1" "$2" "$3" "$CHILD" <<'PY'
import base64, json, sys, urllib.request
api, lo, hi, s = sys.argv[1], int(sys.argv[2]), int(sys.argv[3]), sys.argv[4]
get = lambda p: json.load(urllib.request.urlopen(api + p, timeout=5))
for h in range(lo, hi + 1):
    bid = get(f"/v1/shards/{s}/heights/{h}")["ids"][0]
    b = json.loads(base64.b64decode(get(f"/v1/shards/{s}/blocks/{bid}")["raw"]))
    hd = b["Header"]
    f = json.loads(base64.b64decode(hd["Finality"]))
    c = f.get("Certificate")
    cert = f'{c["Source"]["Height"]}->{c["Target"]["Height"]}' if c else "-"
    print(h, base64.b64decode(hd.get("Producer") or "").decode() or "-", bid, "J", f["Justified"]["Height"], "F", f["Finalized"]["Height"], "cert", cert)
PY
}
producers "$CAPI" 1 $((START + 8)) >"$R/producers-1.txt"
early=$(awk -v s="$START" '$1<s && $2!="-"' "$R/producers-1.txt" | wc -l | tr -d ' ')
on=$(awk -v s="$START" '$1>=s && ($2=="nc1"||$2=="nc2")' "$R/producers-1.txt" | wc -l | tr -d ' ')
other=$(awk -v s="$START" '$1>=s && $2!="-" && $2!="nc1" && $2!="nc2"' "$R/producers-1.txt" | wc -l | tr -d ' ')
[ "$early" = 0 ] || die "$early signed blocks before height $START"
[ "$on" -ge 2 ] && [ "$other" = 0 ] || die "producers from $START: $(awk -v s="$START" '$1>=s' "$R/producers-1.txt" | tr '\n' ' ')"
g=$(election "$CAPI" "" | j election.governed)
[ "$(j Epoch <<<"$g")" = 1 ] || die "governed: $g"
pass term2-produce "heights 1..$((START - 1)) all empty; from $START nc1/nc2 signed $on of 9 blocks, nobody else signed"

wallet delegate --shard "$CHILD" --key account-000 --candidate "$A1" --amount 1coin --wait --timeout 2m >"$R/local-tx.json" || die "local tx on $CHILD: $(cat "$R/local-tx.json")"
LB=$(python3 -c 'import json,sys; t=open(sys.argv[1]).read(); import re; m=re.search(r"\"blockId\": *\"([0-9a-f]+)\"", t); print(m.group(1) if m else "")' "$R/local-tx.json")
[ -n "$LB" ] || die "no block in $(cat "$R/local-tx.json")"
LH=$(height_at "$CAPI")
producers "$CAPI" "$START" "$LH" >"$R/producers-2.txt"
row=$(awk -v b="$LB" '$3==b' "$R/producers-2.txt")
grep -q -E " (nc1|nc2) " <<<"$row" || die "local tx block $LB not a block of nc1/nc2: '$row'"
pass local-tx "account-000 delegated 1 coin on shard $CHILD (funds from the root) in block at height $(cut -d' ' -f1 <<<"$row") signed by $(cut -d' ' -f2 <<<"$row")"

echo "-- restart nc1 inside its term"
stop_pid "$DIR/nc1/node.pid"
RH=$(height_at "$CAPI")
start_node "$DIR/nc1"
wait_at "$NC1" "$RH" 120
wait_at "$CAPI" $((RH + 12)) 120
n1=$(producers "$CAPI" $((RH + 3)) $((RH + 12)) | awk '$2=="nc1"' | wc -l | tr -d ' ')
[ "$n1" -ge 1 ] || die "nc1 stopped producing after restart at $RH"
pass restart "nc1 restarted at child height $RH and signed $n1 blocks in the next 10"

echo "== 7. agreement and conservation"
AT=$(head_of "$CAPI" | cut -d' ' -f2)
sleep 6
ref=""
for a in $(child_apis) "$NC1" "$NC2"; do
	for _ in $(seq 30); do e=$(curl -fsS "$a/v1/election?at=$AT" 2>/dev/null | j election 2>/dev/null) && break; sleep 1; done
	[ -n "$e" ] || die "$a has no block $AT"
	[ -z "$ref" ] && ref=$e
	[ "$e" = "$ref" ] || die "election state at $AT differs on $a"
done
pass agree "$(echo $(child_apis) | wc -w | tr -d ' ') root-member replicas and both newcomers hold the same election state at block ${AT:0:16}"
# The running replicas: shard CHILD's never-started genesis members are
# replaced by the two newcomer nodes (each also follows the root).
python3 - "$NETDIR/network.json" "$CHILD" "$NC1" "$NC2" "http://127.0.0.1:$((API + 691))" "http://127.0.0.1:$((API + 692))" >"$R/running.json" <<'PY'
import json, sys
l = json.load(open(sys.argv[1]))
child = int(sys.argv[2])
for s in l["shards"]:
    if s["id"] == child:
        s["nodes"] = [{"member": m, "verify": "full", "api": a, "follow": [{"shard": 1, "api": f}]}
                      for m, a, f in (("nc1", sys.argv[3], sys.argv[5]), ("nc2", sys.argv[4], sys.argv[6]))]
print(json.dumps(l, indent=1))
PY
python3 "$ROOT/scripts/shardnet-convergence.py" "$R/running.json" 180 >"$R/convergence.txt" 2>&1 || die "convergence: $(tail -5 "$R/convergence.txt")"
cat "$R/convergence.txt"
producers "$CAPI" $((START - 2)) "$(height_at "$CAPI")" >"$R/finality-trace.txt"
pass convergence "6 replicas of shard 1 and 6 of shard $CHILD (4 root members + nc1 + nc2) finalized and agreed on new blocks: $(tr '\n' ' ' <"$R/convergence.txt")"
python3 - "$RAPI" "$CAPI" "$NETDIR/network.json" "$NETDIR/platform.yaml" >"$R/supply.json" <<'PY' || die "supply: $(cat "$R/supply.json")"
import json, sys, urllib.request, yaml
rapi, capi, net, mf = sys.argv[1:]
get = lambda a, p: json.load(urllib.request.urlopen(a + p))
accounts = [a["address"] for a in json.load(open(net))["shards"][0]["faucet"]["accounts"]]
genesis = sum(int(a["amount"]) for s in yaml.safe_load(open(mf))["shards"] for a in s.get("allocations") or [])
total, rows = 0, []
for api in (rapi, capi):
    head = get(api, "/v1/chain/head")["id"]
    e = get(api, f"/v1/election?at={head}")["election"]
    bal = sum(int(get(api, f"/v1/accounts/{a}?at={head}")["balance"]) for a in accounts)
    sp, fl = e["supply"], e["flow"]
    part = bal + int(e["vaultTotal"]) + int(sp["Burned"]) + int(sp["Out"]) - int(sp["In"]) - int(fl["rewarded"]) + int(fl["slashed"])
    rows.append({"api": api, "balances": str(bal), "vaults": e["vaultTotal"], "supply": sp, "flow": fl, "part": str(part)})
    total += part
print(json.dumps({"genesis": str(genesis), "total": str(total), "shards": rows}, indent=1))
sys.exit(0 if total == genesis else 1)
PY
pass supply "Σ balances + vaults + burned + out − in − rewards + penalties over both shards = genesis $(j genesis <"$R/supply.json") (snapshot heads; in-flight messages would show here)"
"$NET" status | awk 'NR>1 && $1 ~ /^s1-/{print $1, $2}' >"$R/pids-after.txt"
diff -u "$R/pids-before.txt" "$R/pids-after.txt" || die "root members restarted"
awk '$2=="-"{bad=1} END{exit !bad}' "$R/pids-after.txt" && die "a root member is down"
awk 'NR>1 && $1 ~ /^s3-/ && $2!="-"{bad=1} END{exit !bad}' <("$NET" status) && die "a genesis member of shard 3 was started"
pass untouched "4 root members kept their PIDs from start to end"

completed=1
printf '{"drill":"bootstrap","term":%d,"child":%d,"activation":%s,"steps":[%s]}\n' "$TERM_SLOTS" "$CHILD" "$ACT" "$(IFS=,; echo "${steps[*]}")" >"$R/bootstrap-drill.json"
echo "== all steps passed; report $R/bootstrap-drill.json"
