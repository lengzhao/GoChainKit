#!/usr/bin/env bash
# Newcomer drill (docs/sharding/validator-election.md): a full-verification
# node whose key no manifest lists joins a running election platform, gets
# elected, produces blocks for one term, loses its seat and keeps verifying.
# 2 shards × 4 genesis members, one process each, 2 s slots, K = 2, terms of
# TERM_SLOTS slots (default 80), 4 seats, 10 coin registration bond.
#   1. keygen creates the newcomer key after init; `config` builds its node
#      (shard 1 signer + shard 2 follower) without touching the manifest;
#   2. it starts late and syncs both shards; before election it signs nothing;
#   3. v00, v01, v02 and the newcomer register with the fixed bond (a wrong
#      amount is refused) and vote; the term-1 lock at the midpoint elects
#      the newcomer and drops genesis member v03;
#   4. an impostor node with the newcomer's member ID and another key runs
#      alongside: it never signs, every newcomer block verifies with the
#      registered key;
#   5. the newcomer is restarted before its term, produces from the term-1
#      boundary on (not one block earlier), is restarted again inside it and
#      keeps producing; v03 stops producing but keeps following;
#   6. v03 registers with a larger vote; term 2 drops the newcomer: it stops
#      signing at the boundary, keeps its head with the others, and after a
#      restart still only verifies;
#   7. the eight genesis processes kept their PIDs and node.yaml throughout.
# Report: $DIR/reports/newcomer-drill.json. KEEP=1 leaves the network up.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export PYTHONPATH="$ROOT/scripts${PYTHONPATH:+:$PYTHONPATH}"
DIR=${DRILL_DIR:-$ROOT/data/newcomer-drill}
BIN="$DIR/bin"
NETDIR="$DIR/net"
NEW="$DIR/newcomer"
IMP="$DIR/impostor"
TERM_SLOTS=${TERM_SLOTS:-80}
P2P=${P2P_PORT:-19800}
API=${API_PORT:-18800}
GATEWAY_LISTEN=${GATEWAY_LISTEN:-127.0.0.1:28898}
GATEWAY="http://$GATEWAY_LISTEN"
NEW_API=127.0.0.1:$((API + 90))
IMP_API=127.0.0.1:$((API + 91))
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
export SHARDNET_DIR=$NETDIR SHARDNET_BIN=$BIN
NET="$ROOT/scripts/shardnet.sh"

[ -e "$DIR" ] && { echo "$DIR exists; remove it or set DRILL_DIR" >&2; exit 1; }
mkdir -p "$BIN" "$DIR/reports"
R="$DIR/reports"
steps=()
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
	[ "${KEEP:-0}" = 1 ] && { echo "network left running: SHARDNET_DIR=$NETDIR $NET stop; kill \$(cat $NEW/node.pid $IMP/node.pid)"; return; }
	[ -n "${gw:-}" ] && kill "$gw" 2>/dev/null || true
	stop_pid "$NEW/node.pid"; stop_pid "$IMP/node.pid"
	"$NET" stop >/dev/null 2>&1 || true
}
# Bash 3.2 may otherwise mask an interrupted run with a successful EXIT trap.
trap 'rc=$?; cleanup; [ -s "$R/newcomer-drill.json" ] || exit 1; exit "$rc"' EXIT

echo "== build"
(cd "$ROOT" && go build -o "$BIN/" ./cmd/gochainkit ./cmd/gochainkit-shard ./cmd/gochainkit-wallet)

echo "== network: 2 shards × 4 members, full verification, term $TERM_SLOTS slots"
"$NET" init --shards 2 --validators 4 --accounts 8 --balance 1000coin --genesis-delay 12s \
	--slot-seconds 2 --delay-seconds 4 --p2p-port "$P2P" --api-port "$API" \
	--follow-p2p-port "${FOLLOW_P2P_PORT:-29800}" --follow-api-port "${FOLLOW_API_PORT:-28800}" \
	--election "$TERM_SLOTS:4:10coin:10coin:1coin" >"$R/init.log"

echo "== 1. newcomer key and node outside the manifest"
"$BIN/gochainkit-shard" keygen --dir "$NEW" >"$R/newcomer-key.json"
"$BIN/gochainkit-shard" keygen --dir "$IMP" >"$R/impostor-key.json"
hexkey() { python3 -c 'import json,sys,base64; print(base64.b64decode(json.load(open(sys.argv[1]))["key"]["bytes"]).hex())' "$1"; }
NEW_KEY=$(hexkey "$R/newcomer-key.json")
grep -q "$(python3 -c 'import base64,sys; print(base64.b64encode(bytes.fromhex(sys.argv[1])).decode())' "$NEW_KEY")" "$NETDIR/platform.yaml" && die "newcomer key in manifest"
grep -q newcomer "$NETDIR/platform.yaml" && die "newcomer ID in manifest"
seeds() { python3 -c 'import json,sys
for s in json.load(open(sys.argv[1]))["shards"]:
    if s["id"]==int(sys.argv[2]):
        for n in s["nodes"]: print(sys.argv[3]+"="+n["p2p"]+"/p2p/"+n["peerId"] if sys.argv[3] else "--seed\n"+n["p2p"]+"/p2p/"+n["peerId"])' "$NETDIR/network.json" "$1" "${2:-}"; }
node_config() { # dir member p2p api followP2P followAPI
	local args=() fs=()
	while read -r a; do args+=("$a"); done < <(seeds 1)
	while read -r a; do fs+=(--follow-seed "$a"); done < <(seeds 2 2)
	"$BIN/gochainkit-shard" config --manifest "$NETDIR/platform.yaml" --shard 1 --member "$2" --dir "$1" \
		--p2p "/ip4/127.0.0.1/tcp/$3" --api "127.0.0.1:$4" "${args[@]}" \
		--follow "2=/ip4/127.0.0.1/tcp/$5,127.0.0.1:$6" "${fs[@]}"
}
node_config "$NEW" newcomer $((P2P + 90)) $((API + 90)) $((P2P + 10090)) $((API + 10090)) >"$R/newcomer-config.log"
node_config "$IMP" newcomer $((P2P + 91)) $((API + 91)) $((P2P + 10091)) $((API + 10091)) >"$R/impostor-config.log"
grep -q "poa/sealer" "$NEW/node.yaml" || die "newcomer config has no sealer"
cfgsum() { python3 -c 'import json,sys,hashlib
for s in json.load(open(sys.argv[1]))["shards"]:
    for n in s["nodes"]: print(n["member"], hashlib.sha256(open(n["config"],"rb").read()).hexdigest())' "$NETDIR/network.json"; }
cfgsum >"$R/configs-before.txt"
pass newcomer-config "keygen after init; config for member newcomer (not in the manifest) assembles a shard-1 sealer/voter and a shard-2 follower"

"$NET" start >/dev/null
sleep 1
"$NET" status | awk 'NR>1{print $1, $2}' >"$R/pids-before.txt"
# A busy port may serve another network even after our own node exited.
awk '$2 == "-" {print $1 " exited during startup" > "/dev/stderr"; bad=1} END {exit bad}' "$R/pids-before.txt" || die "check member logs and port assignments"
start_gateway() {
	"$BIN/gochainkit-shard" gateway --network "$NETDIR/network.json" --listen "$GATEWAY_LISTEN" >>"$R/gateway.log" 2>&1 &
	gw=$!
	for _ in $(seq 200); do
		kill -0 "$gw" 2>/dev/null || die "gateway exited during startup"
		curl -fsS "$GATEWAY/v1/shards" 2>/dev/null | grep -q '"reachable":true' && ! curl -fsS "$GATEWAY/v1/shards" | grep -q '"reachable":false' && return
		sleep 0.3
	done
	die "gateway not ready"
}
start_gateway
start_node() { # dir
	nohup "$BIN/gochainkit" --config "$1/node.yaml" >>"$1/node.log" 2>&1 &
	echo $! >"$1/node.pid"
}

KEYS="$NETDIR/faucet/keys"
wallet() { "$BIN/gochainkit-wallet" account "$@" --api "$GATEWAY" --keystore "$KEYS"; }
j() { python3 -c 'import json,sys; v=json.load(sys.stdin)
for k in sys.argv[1].split("."): v=v[int(k)] if isinstance(v,list) else v[k]
print(json.dumps(v) if isinstance(v,(dict,list)) else v)' "$1"; }
addr() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["shards"][0]["faucet"]["accounts"][int(sys.argv[2])]["address"])' "$NETDIR/network.json" "$1"; }
signer() { python3 -c 'import yaml,sys,base64
m=yaml.safe_load(open(sys.argv[1]))
for s in m["shards"]:
    for v in s["members"]:
        if v["id"]==sys.argv[2]: print(base64.b64decode(v["key"]["bytes"]).hex())' "$NETDIR/platform.yaml" "$1"; }
head_of() { # api-base -> "height id"
	curl -fsS --max-time 2 "$1/v1/chain/head" | python3 -c 'import json,sys,base64,shard_wire; r=json.load(sys.stdin); print(shard_wire.view(base64.b64decode(r["data"]))["Header"]["Height"], r["id"])'
}
height() { curl -fsS "$GATEWAY/v1/shards/$1/chain/head" | python3 -c 'import json,sys,base64,shard_wire; b=shard_wire.view(base64.b64decode(json.load(sys.stdin)["data"])); print(b["Header"]["Height"])'; }
wait_height() { # shard height
	for _ in $(seq 900); do [ "$(height "$1" 2>/dev/null || echo 0)" -ge "$2" ] && return; sleep 1; done
	die "shard $1 did not reach height $2"
}
election() { curl -fsS "$GATEWAY/v1/shards/$1/election$2"; }
member_ids() { python3 -c 'import json,sys; print(",".join(r["member"]["ID"] for r in json.load(sys.stdin)["term"][sys.argv[1]]))' "$1"; }
# block_at API SHARD H: the canonical block ID at height H on node API.
block_at() { curl -fsS "$1/v1/shards/$2/heights/$3" | python3 -c 'import json,sys; print(json.load(sys.stdin)["ids"][0])'; }
# producers FROM TO: "height producer" of shard-1 canonical blocks read from
# genesis member s1-v00 (placeholder blocks print "-").
producers() {
	python3 - "http://127.0.0.1:$API" "$1" "$2" <<'EOF2'
import base64, json, sys, urllib.request, shard_wire
api, lo, hi = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
get = lambda p: json.load(urllib.request.urlopen(api + p))
members = [f"s1-v{i:02d}" for i in range(4)]
for h in range(1, hi + 1):
    bid = get(f"/v1/shards/1/heights/{h}")["ids"][0]
    hdr = shard_wire.view(base64.b64decode(get(f"/v1/shards/1/blocks/{bid}")["raw"]))["Header"]
    announcement = base64.b64decode(hdr["Committee"])[34:]
    if announcement:
        members = []
        pos = 1
        for _ in range(announcement[0]):
            for field in range(3):
                size = announcement[pos]
                pos += 1
                if field == 0:
                    members.append(announcement[pos:pos+size].decode())
                pos += size
    index = hdr["ProducerIndex"]
    if h >= lo:
        print(h, members[index] if index is not None else "-")
EOF2
}
synced() { # api-base: newcomer head within 2 of the members'
	local nh mh
	nh=$(head_of "$1" | cut -d' ' -f1)
	mh=$(height 1)
	[ $((mh - nh)) -le 2 ] && [ $((nh - mh)) -le 2 ]
}
wait_synced() {
	for _ in $(seq 120); do synced "$1" 2>/dev/null && return; sleep 1; done
	die "$1 not synced (members at $(height 1))"
}

echo "== 2. newcomer joins late and syncs"
wait_height 1 3
start_node "$NEW"
wait_synced "http://$NEW_API"
for s in 1 2; do
	h=$(($(height "$s") - 3))
	a=$(block_at "http://$NEW_API" "$s" "$h") && b=$(block_at "http://127.0.0.1:$API" "$s" "$h") || die "shard $s height $h unreadable"
	[ -n "$a" ] && [ "$a" = "$b" ] || die "newcomer shard $s block $h: $a, member: $b"
done
pass sync "started at shard-1 height ≥3, reached the members' head on shard 1 and shard 2 with identical blocks"

echo "== 3. registration with the fixed bond"
bad=$(wallet candidate --shard 1 --key account-007 --member-id bogus --member-keystore "$IMP/keys" --signer-key "$(hexkey "$R/impostor-key.json")" --amount 9coin --wait --timeout 20s 2>&1 || true)
grep -q '"blockId"' <<<"$bad" && die "9 coin registration accepted: $bad"
votes=(30 20 15)
pids=()
for i in 0 1 2; do
	wallet candidate --shard 1 --key "account-00$i" --member-id "s1-v0$i" --member-keystore "$NETDIR/nodes/s1-v0$i/keys" --signer-key "$(signer "s1-v0$i")" --amount 10coin --wait >"$R/candidate-$i.json" &
	pids+=($!)
done
wallet candidate --shard 1 --key account-003 --member-id newcomer --member-keystore "$NEW/keys" --signer-key "$NEW_KEY" --amount 10coin --wait >"$R/candidate-newcomer.json" &
pids+=($!)
for p in "${pids[@]}"; do wait "$p" || die "candidate registration failed"; done
for f in "$R"/candidate-*.json; do grep -q '"blockId"' "$f" || die "$f: $(cat "$f")"; done
dup=$(wallet candidate --shard 1 --key account-006 --member-id newcomer --member-keystore "$IMP/keys" --signer-key "$(hexkey "$R/impostor-key.json")" --amount 10coin --wait --timeout 20s 2>&1 || true)
grep -q '"blockId"' <<<"$dup" && die "second registration of member ID newcomer accepted: $dup"
for i in 0 1 2; do
	wallet delegate --shard 1 --key "account-00$i" --candidate "$(addr "$i")" --amount "${votes[$i]}coin" --wait >"$R/vote-$i.json"
done
[ "$(height 1)" -lt "$((TERM_SLOTS / 2))" ] || die "registration finished after the midpoint; raise TERM_SLOTS"
pass register "9 coin bond refused; v00,v01,v02,newcomer registered with 10 coin; newcomer ID under another key refused; votes ${votes[*]}"

echo "== 4. impostor with the newcomer's ID and another key"
start_node "$IMP"
wait_synced "http://$IMP_API"
pass impostor-up "node with member ID newcomer and an unregistered key follows shard 1"

echo "== 5. term 1 elects the newcomer"
mid=$((TERM_SLOTS / 2))
wait_height 1 $((mid + 1))
t1=$(election 1 /terms/1)
echo "$t1" >"$R/term1.json"
[ "$(j term.status <<<"$t1")" = elected ] || die "term 1: $t1"
m1=$(member_ids members <<<"$t1")
[ "$m1" = "s1-v00,s1-v01,s1-v02,newcomer" ] || die "term 1 members $m1"
[ "$(curl -fsS "http://$NEW_API/v1/election/terms/1" | member_ids members)" = "$m1" ] || die "newcomer sees another term 1"
pass term1-lock "locked at height $mid: $m1"
echo "-- restart the newcomer before its term"
stop_pid "$NEW/node.pid"
[ -e "$NEW/sealer-slot.cbor" ] && die "newcomer signed before its term"
start_node "$NEW"
wait_synced "http://$NEW_API"
wait_height 1 $((TERM_SLOTS + 8))
producers 1 $((TERM_SLOTS + 8)) >"$R/producers-term1-start.txt"
early=$(awk -v t="$TERM_SLOTS" '$2=="newcomer" && $1<t' "$R/producers-term1-start.txt" | wc -l | tr -d ' ')
on=$(awk -v t="$TERM_SLOTS" '$2=="newcomer" && $1>=t' "$R/producers-term1-start.txt" | wc -l | tr -d ' ')
v03late=$(awk -v t="$TERM_SLOTS" '$2=="s1-v03" && $1>=t' "$R/producers-term1-start.txt" | wc -l | tr -d ' ')
[ "$early" = 0 ] || die "newcomer produced $early blocks before height $TERM_SLOTS"
[ "$on" -ge 1 ] || die "newcomer produced nothing from height $TERM_SLOTS: $(tail -10 "$R/producers-term1-start.txt")"
[ "$v03late" = 0 ] || die "dropped v03 produced in term 1"
first=$(awk '$2=="newcomer"{print $1; exit}' "$R/producers-term1-start.txt")
pass term1-produce "newcomer: 0 blocks below $TERM_SLOTS, first at $first, $on in [$TERM_SLOTS,$((TERM_SLOTS + 8))]; dropped v03 produced none"
synced "http://127.0.0.1:$((API + 3))" || die "dropped v03 stopped following"
pass v03-follows "dropped genesis member v03 keeps the members' head"

echo "-- restart the newcomer inside its term"
stop_pid "$NEW/node.pid"
rh=$(height 1)
start_node "$NEW"
wait_synced "http://$NEW_API"
wait_height 1 $((rh + 12))
n2=$(producers $((rh + 1)) $((rh + 12)) | awk '$2=="newcomer"' | wc -l | tr -d ' ')
[ "$n2" -ge 1 ] || die "newcomer stopped producing after restart at $rh"
pass restart-in-term "restarted at height $rh, produced $n2 blocks in the next 12"

echo "== 6. term 2 drops the newcomer"
wallet candidate --shard 1 --key account-004 --member-id s1-v03 --member-keystore "$NETDIR/nodes/s1-v03/keys" --signer-key "$(signer s1-v03)" --amount 10coin --wait >"$R/candidate-v03.json"
wallet delegate --shard 1 --key account-004 --candidate "$(addr 4)" --amount 25coin --wait >"$R/vote-v03.json"
[ "$(height 1)" -lt $((TERM_SLOTS + mid)) ] || die "v03 vote after the term-2 lock; raise TERM_SLOTS"
wait_height 1 $((TERM_SLOTS + mid + 1))
t2=$(election 1 /terms/2)
echo "$t2" >"$R/term2.json"
m2=$(member_ids members <<<"$t2")
grep -q newcomer <<<"$m2" && die "term 2 kept the newcomer: $m2"
grep -q s1-v03 <<<"$m2" || die "term 2 members $m2"
pass term2-lock "locked at height $((TERM_SLOTS + mid)): $m2"
end=$((2 * TERM_SLOTS + 10))
wait_height 1 "$end"
producers "$TERM_SLOTS" "$end" >"$R/producers-term1-2.txt"
in1=$(awk -v a="$TERM_SLOTS" -v b=$((2 * TERM_SLOTS)) '$2=="newcomer" && $1>=a && $1<b' "$R/producers-term1-2.txt" | wc -l | tr -d ' ')
after=$(awk -v b=$((2 * TERM_SLOTS)) '$2=="newcomer" && $1>=b' "$R/producers-term1-2.txt" | wc -l | tr -d ' ')
[ "$after" = 0 ] || die "newcomer produced $after blocks after losing its seat"
synced "http://$NEW_API" || die "dropped newcomer stopped following"
pass term2-drop "newcomer produced $in1 blocks in term 1 and 0 from height $((2 * TERM_SLOTS)); still at the members' head"
echo "-- restart the dropped newcomer"
stop_pid "$NEW/node.pid"
slot_before=$(cksum < "$NEW/sealer-slot.cbor")
start_node "$NEW"
wait_synced "http://$NEW_API"
rh=$(height 1)
wait_height 1 $((rh + 10))
[ "$(cksum < "$NEW/sealer-slot.cbor")" = "$slot_before" ] || die "dropped newcomer signed after restart"
synced "http://$NEW_API" || die "dropped newcomer lost the head after restart"
pass restart-dropped "after restart: no signature (slot record unchanged $slot_before), head follows"

echo "== 4b. impostor never signed"
[ -e "$IMP/sealer-slot.cbor" ] && die "impostor signed"
synced "http://$IMP_API" || die "impostor not following"
total=$(awk '$2=="newcomer"' "$R/producers-term1-start.txt" "$R/producers-term1-2.txt" | sort -u | wc -l | tr -d ' ')
pass impostor "same member ID with another key: no slot record, never signed; all $total newcomer blocks were accepted under the registered key"

echo "== 7. genesis processes untouched"
"$NET" status | awk 'NR>1{print $1, $2}' >"$R/pids-after.txt"
diff -u "$R/pids-before.txt" "$R/pids-after.txt" || die "genesis member processes changed"
cfgsum >"$R/configs-after.txt"
diff -u "$R/configs-before.txt" "$R/configs-after.txt" || die "genesis member configs changed"
awk '$2=="-"{bad=1} END{exit !bad}' "$R/pids-after.txt" && die "a genesis member is down"
pass untouched "8 genesis members: same PIDs and node.yaml hashes from start to end"

printf '{"drill":"newcomer","term":%d,"steps":[%s]}\n' "$TERM_SLOTS" "$(IFS=,; echo "${steps[*]}")" >"$R/newcomer-drill.json"
echo "== all steps passed; report $R/newcomer-drill.json"
