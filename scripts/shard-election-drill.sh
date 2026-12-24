#!/usr/bin/env bash
# Multi-process election drill (docs/sharding/validator-election.md) on a
# fresh full-verification network: 2 shards × 5 members, one process each,
# 2 s slots, K = 2, terms of TERM_SLOTS slots (default 90), 4 seats, reward 1 coin
# per normal block, accelerated trial penalty of 5% per missed slot. Through the wallet and gateway:
#   1. five funded accounts on shard 1 register the five members' signing
#      keys with equal 10 coin bonds (each member key signs its consent from
#      its node keystore) and cast separate votes;
#   2. a shard-2 account votes for the weakest candidate across the edge
#      (real principal; the vote lifts it into the elected set) and votes
#      for an unknown candidate (principal credited on shard 1);
#   3. the midpoint of term 0 locks term 1: the top four members;
#      shard 2 has no candidates and keeps its genesis set;
#   4. a delegation after the lock counts only for term 2; unbonding stops
#      its vote at once, redemption fails before one full term and pays the
#      then net value after;
#   5. term 1 starts on the boundary; producers' vaults gain rewards;
#   6. one elected member is stopped: its slots become placeholder blocks, its
#      each missed slot reduces the whole vault balance;
#   7. term 2, ranked by effective stake, replaces the absent member;
#      the network keeps finalizing with the new set;
#   8. every node is restarted: the election state at a fixed block replays
#      identically and the chains continue;
#   9. supply: Σ balances + vaults + burned + out − in − rewards + penalties
#      over both shards equals the genesis allocations;
#  10. offline audit (gochainkit-shard audit) of every stopped member's
#      chain database: seals by the announced set of each term, finality
#      certificates and their progress across the restart, member agreement,
#      per-vote principal attribution, and altered copies that must fail.
# Report: $DIR/reports/election-drill.json. KEEP=1 leaves the network up.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export PYTHONPATH="$ROOT/scripts${PYTHONPATH:+:$PYTHONPATH}"
DIR=${DRILL_DIR:-$ROOT/data/election-drill}
BIN="$DIR/bin"
NETDIR="$DIR/net"
TERM_SLOTS=${TERM_SLOTS:-90}
GATEWAY_LISTEN=${GATEWAY_LISTEN:-127.0.0.1:28998}
GATEWAY="http://$GATEWAY_LISTEN"
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
export SHARDNET_DIR=$NETDIR SHARDNET_BIN=$BIN
NET="$ROOT/scripts/shardnet.sh"
COIN=1000000000000000000

[ -e "$DIR" ] && { echo "$DIR exists; remove it or set DRILL_DIR" >&2; exit 1; }
mkdir -p "$BIN" "$DIR/reports"
R="$DIR/reports"
steps=()
pass() { steps+=("$(python3 -c 'import json,sys; print(json.dumps({"step":sys.argv[1],"status":"passed","detail":sys.argv[2]}))' "$1" "${2:-}")"); echo "PASS $1 ${2:-}"; }
die() { echo "FAIL $*" >&2; exit 1; }
cleanup() {
	[ "${KEEP:-0}" = 1 ] && { echo "network left running: SHARDNET_DIR=$NETDIR $NET stop"; return; }
	[ -n "${gw:-}" ] && kill "$gw" 2>/dev/null || true
	"$NET" stop >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "== build"
(cd "$ROOT" && go build -o "$BIN/" ./cmd/gochainkit ./cmd/gochainkit-shard ./cmd/gochainkit-wallet)

echo "== network: 2 shards × 5 members, full verification, term $TERM_SLOTS slots"
"$NET" init --shards 2 --validators 5 --accounts 8 --balance 1000coin --genesis-delay 12s \
	--slot-seconds 2 --delay-seconds 4 --p2p-port "${P2P_PORT:-19700}" --api-port "${API_PORT:-18700}" \
	--follow-p2p-port "${FOLLOW_P2P_PORT:-29700}" --follow-api-port "${FOLLOW_API_PORT:-28700}" \
	--election "$TERM_SLOTS:4:10coin:10coin:1coin" --absence-ppm 50000 >"$R/init.log"
"$NET" start >/dev/null
start_gateway() {
	"$BIN/gochainkit-shard" gateway --network "$NETDIR/network.json" --listen "$GATEWAY_LISTEN" >>"$R/gateway.log" 2>&1 &
	gw=$!
	for _ in $(seq 200); do
		curl -fsS "$GATEWAY/v1/shards" 2>/dev/null | grep -q '"reachable":true' && ! curl -fsS "$GATEWAY/v1/shards" | grep -q '"reachable":false' && return
		sleep 0.3
	done
	die "gateway not ready"
}
start_gateway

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
height() { curl -fsS "$GATEWAY/v1/shards/$1/chain/head" | python3 -c 'import json,sys,base64,shard_wire; b=shard_wire.view(base64.b64decode(json.load(sys.stdin)["data"])); print(b["Header"]["Height"])'; }
wait_height() { # shard height
	for _ in $(seq 600); do [ "$(height "$1" 2>/dev/null || echo 0)" -ge "$2" ] && return; sleep 1; done
	die "shard $1 did not reach height $2"
}
election() { curl -fsS "$GATEWAY/v1/shards/$1/election$2"; }
vault() { election 1 "" | python3 -c 'import json,sys
for c in json.load(sys.stdin)["election"]["candidates"]:
    if c["member"]["ID"]==sys.argv[1]: print(json.dumps(c))' "$1"; }
member_ids() { python3 -c 'import json,sys; print(",".join(r["member"]["ID"] for r in json.load(sys.stdin)["term"][sys.argv[1]]))' "$1"; }

check_ranking() {
    election 1 "" | python3 -c 'import json,sys
e=json.load(sys.stdin)["election"]
def names(field): return ",".join(r["member"]["ID"] for r in e[field])
assert names("topN")==sys.argv[1] and names("reserves")==sys.argv[2], (names("topN"),names("reserves"))' "$1" "$2"
}

echo "== 1. candidates on shard 1"
votes=(30 20 15 10 5)
pids=()
for i in 0 1 2 3 4; do
	wallet candidate --shard 1 --key "account-00$i" --member-id "s1-v0$i" --member-keystore "$NETDIR/nodes/s1-v0$i/keys" --signer-key "$(signer "s1-v0$i")" --amount 10coin --wait >"$R/candidate-$i.json" &
	pids+=($!)
done
for p in "${pids[@]}"; do wait "$p" || die "candidate registration failed"; done
for i in 0 1 2 3 4; do grep -q '"blockId"' "$R/candidate-$i.json" || die "candidate $i: $(cat "$R/candidate-$i.json")"; done
n=$(election 1 "" | python3 -c 'import json,sys; print(len(json.load(sys.stdin)["election"]["candidates"]))')
[ "$n" = 5 ] || die "$n candidates registered"
pids=()
for i in 0 1 2 3 4; do
    wallet delegate --shard 1 --key "account-00$i" --candidate "$(addr "$i")" --amount "${votes[$i]}coin" --wait >"$R/vote-$i.json" &
    pids+=($!)
done
for p in "${pids[@]}"; do wait "$p" || die "self-vote failed"; done
check_ranking s1-v00,s1-v01,s1-v02,s1-v03 s1-v04
pass candidates "5 registered, bonds 10 coin each, separate votes ${votes[*]} coin"

[ "${STOP_AFTER:-}" = 1 ] && { KEEP=1; exit 0; }
echo "== 2. neighbor votes from shard 2"
C4=$(addr 4)
wallet delegate --shard 2 --dst-shard 1 --key account-005 --candidate "$C4" --amount 6coin --wait >"$R/xvote.json"
wallet delegate --shard 2 --dst-shard 1 --key account-005 --candidate "$(printf '%064d' 7)" --amount 2coin --wait >"$R/xvote-bad.json"
V5=$(addr 5)
for _ in $(seq 60); do
	h=$(curl -fsS "$GATEWAY/v1/shards/1/election/vaults/$C4/holders/$V5" | j holding.active)
	[ "$h" != 0 ] && break; sleep 1
done
[ "$h" = "$((6 * 10000))$(printf '%018d' 0)" ] || die "cross-shard shares $h"
b5=$(wallet balance --shard 1 --key account-005 | j balance)
[ "$b5" = "$(python3 -c "print(1000*$COIN+2*$COIN)")" ] || die "failed vote principal not on shard 1: $b5"
check_ranking s1-v00,s1-v01,s1-v02,s1-v04 s1-v03
[ "$(j vote.status <"$R/xvote.json")" = minted ] && [ "$(j vote.status <"$R/xvote-bad.json")" = credited ] || die "unexpected vote results"
pass cross-shard-vote "6 coin -> shares 1:10000 on shard 1; failed vote credited 2 coin to the voter on shard 1"

echo "== 3. term 1 locked at the midpoint"
mid=$((TERM_SLOTS / 2))
[ "$(height 1)" -lt "$mid" ] || die "registration finished after the midpoint; raise TERM_SLOTS"
wait_height 1 $((mid + 1))
t1=$(election 1 /terms/1)
echo "$t1" >"$R/term1.json"
[ "$(j term.status <<<"$t1")" = elected ] && [ "$(j term.lockedAt <<<"$t1")" = "$mid" ] || die "term 1: $t1"
[ "$(member_ids members <<<"$t1")" = "s1-v00,s1-v01,s1-v02,s1-v04" ] || die "term 1 order: $t1"
[ "$(election 2 /terms/1 | j term.status)" = insufficient ] || die "shard 2 term 1"
pass term1-lock "locked at height $mid: members v00,v01,v02,v04 (v04 lifted by the neighbor vote); shard 2 keeps its genesis set"

echo "== 4. delegation after the lock, unbonding"
C1=$(addr 1)
wallet delegate --shard 1 --key account-006 --candidate "$C1" --amount 10coin --wait >/dev/null
before=$(vault s1-v01 | j effective)
wallet unbond --shard 1 --key account-006 --candidate "$C1" --shares "$((50000))$(printf '%018d' 0)" --wait >"$R/unbond.json"
after=$(vault s1-v01 | j effective)
python3 -c "import sys; b,a=int('$before'),int('$after'); sys.exit(0 if b-a>=5*$COIN-2 else 1)" || die "unbonding did not reduce the vote: $before -> $after"
redeem=$(wallet redeem --shard 1 --key account-006 --candidate "$C1" --ticket 1 --wait --timeout 30s 2>&1 || true)
grep -q "unlocks at slot\|invalid_transaction" <<<"$redeem" || die "early redeem: $redeem"
UNBOND_AT=$(height 1)
pass unbond "vote fell $before -> $after at once; redemption before one term refused"

echo "== 5. term 1 begins"
wait_height 1 $((TERM_SLOTS + 2))
g=$(election 1 "" | j election.governed)
[ "$(j Epoch <<<"$g")" = 1 ] && [ "$(python3 -c 'import json,sys; print(",".join(m["ID"] for m in json.loads(sys.argv[1])["Members"]))' "$g")" = "s1-v00,s1-v01,s1-v02,s1-v04" ] || die "governed after the boundary: $g"
rewarded=$(election 1 "" | j election.flow.rewarded)
[ "$rewarded" != 0 ] || die "no rewards"
echo "== 6. stop elected member s1-v02"
"$NET" stop s1-v02 >/dev/null
stopped=$(height 1)
pass term1-start "epoch 1 active from height $TERM_SLOTS; rewards so far $rewarded; s1-v02 stopped at height $stopped"
wait_height 1 $((stopped + 30))
d=$(vault s1-v02)
echo "$d" >"$R/v02-absent.json"
slashed=$(election 1 "" | j election.flow.slashed)
[ "$slashed" != 0 ] || die "no penalty"
pass absence "cumulative deductions $slashed"

echo "== 7. term 2 replaces the absent member"
wait_height 1 $((TERM_SLOTS + mid + 1))
t2=$(election 1 /terms/2)
echo "$t2" >"$R/term2.json"
m2=$(member_ids members <<<"$t2")
grep -q s1-v03 <<<"$m2" && ! grep -q s1-v02 <<<"$m2" || die "term 2 members $m2"
wait_height 1 $((2 * TERM_SLOTS + 8))
[ "$(election 1 "" | j election.governed.Epoch)" = 2 ] || die "term 2 not active"
"$NET" start s1-v02 >/dev/null
pass term2 "members $m2; newly elected v03 took the seat of the absent v02"

echo "== 4b. redemption after one full term"
wait_height 1 $((UNBOND_AT + TERM_SLOTS + 2))
wallet redeem --shard 1 --key account-006 --candidate "$C1" --ticket 1 --wait >"$R/redeem.json"
h6=$(curl -fsS "$GATEWAY/v1/shards/1/election/vaults/$C1/holders/$(addr 6)")
[ "$(j holding.tickets.0.redeemed <<<"$h6")" = True ] || die "ticket not redeemed: $h6"
pass redeem "ticket 1 redeemed at net value after $TERM_SLOTS slots"

echo "== 8. restart every node"
at=$(curl -fsS "$GATEWAY/v1/shards/1/chain/head" | j id)
sleep 6
before=$(curl -fsS "$GATEWAY/v1/shards/1/election?at=$at" | j election)
kill "$gw" 2>/dev/null || true; wait "$gw" 2>/dev/null || true
"$NET" stop >/dev/null
"$NET" start >/dev/null
start_gateway
for _ in $(seq 120); do
	after=$(curl -fsS "$GATEWAY/v1/shards/1/election?at=$at" 2>/dev/null | j election 2>/dev/null || true)
	[ -n "$after" ] && break; sleep 1
done
[ "$before" = "$after" ] || die "election state at $at differs after restart"
h=$(height 1); wait_height 1 $((h + 10))
pass restart "state at block ${at:0:16} identical after restart; shard 1 advanced past $((h + 10))"

echo "== 9. supply"
python3 - "$GATEWAY" "$NETDIR/network.json" "$NETDIR/platform.yaml" >"$R/supply.json" <<'EOF'
import json, sys, urllib.request, yaml
gw, net, mf = sys.argv[1:]
get = lambda p: json.load(urllib.request.urlopen(gw + p))
accounts = [a["address"] for a in json.load(open(net))["shards"][0]["faucet"]["accounts"]]
genesis = sum(int(a["amount"]) for s in yaml.safe_load(open(mf))["shards"] for a in s.get("allocations") or [])
total, rows = 0, []
for s in (1, 2):
    head = get(f"/v1/shards/{s}/chain/head")["id"]
    e = get(f"/v1/shards/{s}/election?at={head}")["election"]
    bal = sum(int(get(f"/v1/shards/{s}/accounts/{a}?at={head}")["balance"]) for a in accounts)
    sp, fl = e["supply"], e["flow"]
    part = bal + int(e["vaultTotal"]) + int(sp["Burned"]) + int(sp["Out"]) - int(sp["In"]) - int(fl["rewarded"]) + int(fl["slashed"])
    rows.append({"shard": s, "balances": str(bal), "vaults": e["vaultTotal"], "supply": sp, "flow": fl, "part": str(part)})
    total += part
print(json.dumps({"genesis": str(genesis), "total": str(total), "shards": rows}, indent=1))
sys.exit(0 if total == genesis else 1)
EOF
[ $? = 0 ] || die "supply: $(cat "$R/supply.json")"
pass supply "Σ over both shards equals genesis $(j genesis <"$R/supply.json")"

echo "== 10. offline audit of every member's chain database"
# Head heights alone cannot show that blocks were sealed by the term's set
# or that finality advanced: stop everything and check the stored blocks.
kill "$gw" 2>/dev/null || true; wait "$gw" 2>/dev/null || true
"$NET" stop >/dev/null
"$BIN/gochainkit-shard" audit --net "$NETDIR" --restart-head "$at" --restart-resumed "$h" --out "$R/audit.json" ||
	die "offline audit: $(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["failures"])' "$R/audit.json")"
pass audit "seals by each term's announced set, certificates, finality across the restart, per-vote attribution and negative cases"

printf '{"drill":"election","term":%d,"steps":[%s]}\n' "$TERM_SLOTS" "$(IFS=,; echo "${steps[*]}")" >"$R/election-drill.json"
echo "== all steps passed; report $R/election-drill.json"
