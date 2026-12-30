#!/usr/bin/env bash
# Exercise the demo's real polling and evidence comparisons offline.
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$PWD
R=$(mktemp -d)
# bash 3.2 (macOS) exits 0 from an EXIT trap after an unbound variable:
# count only a run that reached the end.
trap 'rc=$?; rm -rf "$R"; [ -n "${completed:-}" ] || { echo "FAIL negative tests aborted" >&2; rc=1; }; exit $rc' EXIT
GATEWAY=mock
EXPECTED_STAGE=final
export DEMO_DELAY_SLOTS=2
export DEMO_PLATFORM_ID=$(printf '11%.0s' {1..32})
PP=pp
die() { echo "FAIL $*" >&2; exit 1; }
show() { cat >/dev/null; }
# One polling attempt per case. A timeout must reject a nonfinal response.
seq() { echo "${attempts:-1}"; }
sleep() { :; }
eval "$(awk '/^(verify_view|verify_transfers|track|read_failure_check|restart_check)\(\) \{/,/^\}/' scripts/shard-wallet-demo.sh)"
A=$(printf '%064d' 1)
B=$(printf '%064d' 2)
transfer_ids=([1]="$A" [2]="$B")
transfer_amounts=("" 50 20)
answer() {
	python3 - "$@" <<'PY'
import sys, json
src, tx, amount, status, mutation = sys.argv[1:]
src = int(src)
credited = status == "credited"
v = dict(origin=src, tx=tx, dst=3-src, status=status, final=True, hops=[])
if credited:
    v["amount"] = amount
else:
    # cap/shard.MessageID for the test platform, shard 1, transaction A, seq 0.
    v["id"] = "ef10bb3b5dff03b1884f0c419bb4bbe05fc0cd2eb77b9fddb5c49772f6ea30c2"
    if mutation == "missing_id": del v["id"]
    if mutation == "zero_id": v["id"] = "0"*64
    if mutation == "wrong_id": v["id"] = "f"*64
    v.update(seq=0, contract="contract_pp", result={"status": status})
for shard, slot, role in [(src, 10, "sent"), (3-src, 12, "credited" if credited else "executed")]:
    v["hops"].append(dict(shard=shard, slot=str(slot), actualSlot=str(slot), role=role,
                          verified=True, found=True, height=str(slot), block=str(shard)*64, final=True))
target = v["hops"][1]
if mutation == "other": v["tx"] = "f"*64
if mutation == "unverified": target["verified"] = False
if mutation == "amount": v["amount"] = "49"
if mutation == "moved": target["block"] = "c"*64
if mutation == "pending": v["final"] = target["final"] = False
if mutation == "partial": target["final"] = False
if mutation == "conflict": target["conflict"] = "wrong"
if mutation == "wrong_result": v["result"]["status"] = "success"
# Chain 2 stopped: the gateway's answer for an unreadable destination
# (cmd/gochainkit-shard/gateway/transfer.go), then variants that are not one.
if mutation.startswith("down"):
    v.update(status="incomplete", final=False)
    v["hops"][1] = dict(shard=3-src, slot="12", error="destination unavailable", verified=False, found=False, final=False)
    t, s0 = v["hops"][1], v["hops"][0]
    if mutation == "down_unknown": v.update(status="unknown", hops=[])
    if mutation == "down_inflight": v["status"] = "in_flight"; del t["error"]
    if mutation == "down_conflict": t.update(found=True, conflict="destination references another source block"); del t["error"]
    if mutation == "down_missing": del t["error"]
    if mutation == "down_source_moved": s0["block"] = "c"*64
    if mutation == "down_source_nonfinal": s0["final"] = False
    if mutation == "down_final": v["final"] = True
    if mutation == "down_recredit": v.update(status="credited"); t.update(verified=True, found=True, block="c"*64, height="12", actualSlot="12", role="credited"); del t["error"]
    if mutation == "down_other_tx": v["tx"] = "f"*64
    if mutation == "down_source_error": s0["error"] = "source unavailable"
if mutation == "nonfinal_target": target["final"] = False; v["final"] = False
print(json.dumps(v))
PY
}
curl() {
	local url=$2 src
	for src in "${!transfer_ids[@]}"; do
		if [ "$url" = "mock/v1/transfers/$src/${transfer_ids[$src]}" ]; then
			if [ "${mock_phase:-}" = back ] && [ -f "$R/first-back" ]; then
				mv "$R/first-back" "$R/observed"
				cat "$R/observed"
				return
			fi
			# An HTTP error answer (curl -f exits 22) is never evidence.
			if [ "$(cat "$R/reply-$src")" = ERROR ]; then return 22; fi
			cat "$R/reply-$src"
			return
		fi
	done
	[ "$url" = "mock/v1/messages/1/$A/0" ] || return 1
	cat "$R/reply-message"
}
reject() {
	local label=$1
	shift
	if ( "$@" ) >"$R/rejected" 2>&1; then die "accepted $label"; fi
	grep -q '^FAIL ' "$R/rejected" || die "unexpected error: $label"
	echo "ok   rejected $label"
}
for src in 1 2; do
	answer "$src" "${transfer_ids[$src]}" "${transfer_amounts[$src]}" credited pending >"$R/reply-$src"
	python3 scripts/shard-demo-check.py transfer "$R/reply-$src" "$src" "${transfer_ids[$src]}" "$((3-src))" "${transfer_amounts[$src]}" >"$R/transfer-$src-evidence.json"
done
verify_transfers before-restart
verify_transfers after-restart
for src in 1 2; do
	answer "$src" "${transfer_ids[$src]}" "${transfer_amounts[$src]}" credited ok >"$R/reply-$src"
done
verify_transfers final
( unset 'transfer_ids[2]'; verify_transfers final ) # QUICK only submits 1 -> 2
for src in 1 2; do
	for mutation in other unverified amount moved pending partial conflict; do
		answer "$src" "${transfer_ids[$src]}" "${transfer_amounts[$src]}" credited "$mutation" >"$R/reply-$src"
		reject "transfer $src $mutation" verify_transfers final
	done
	answer "$src" "${transfer_ids[$src]}" "${transfer_amounts[$src]}" credited ok >"$R/reply-$src"
done
for status in failed success; do
	answer 1 "$A" 0 "$status" pending >"$R/reply-message"
	track "$A" 0 "$status"
	check=(verify_view "v1/messages/1/$A/0" "$R/final" "$R/message-$A-0-evidence.json" final message 1 "$A" 0 2 contract_pp "$status")
	answer 1 "$A" 0 "$status" ok >"$R/reply-message"
	"${check[@]}"
	for mutation in moved pending partial other; do
		answer 1 "$A" 0 "$status" "$mutation" >"$R/reply-message"
		reject "message $status $mutation" "${check[@]}"
	done
	reject "wrong tx on arrival" track "$A" 0 "$status"
	for mutation in missing_id zero_id wrong_id; do
		answer 1 "$A" 0 "$status" "$mutation" >"$R/reply-message"
		reject "$status $mutation on arrival" track "$A" 0 "$status"
		reject "$status $mutation at finality" "${check[@]}"
	done
done
answer 1 "$A" 0 failed wrong_result >"$R/reply-message"
reject "failed Pong with success result" track "$A" 0 failed

# Chain 2 read failure after the 1 -> 2 transfer is final, and recovery.
pass() { :; }
members_of() { echo m2a m2b; }
NET=net
OBSERVE_TIMEOUT=1s
# Per phase (up, down, back): gateway reply, wallet tracking and balances.
net() { mock_phase=$([ "$1" = stop ] && echo down || echo back); cp "$R/gw-$mock_phase" "$R/reply-1"; }
wallet() {
	OUT=$(python3 - "$R/track-$mock_phase" "$R/gw-$mock_phase" <<'PYTHON'
import json, sys
with open(sys.argv[1]) as f, open(sys.argv[2]) as g:
    track = json.load(f)
    track["status"] = json.load(g)
    print(json.dumps(track))
PYTHON
)
}
bal() { OUT=$(cat "$R/bal-$mock_phase"); }
accounts() { echo "$1"; }
tracking() { # stage[!flag]... -> wallet track output
	python3 - "$A" "$@" <<'PY'
import json, sys
tx, stages = sys.argv[1], sys.argv[2:]
hist = []
for st in stages:
    name, *flags = st.split("!")
    status = {"included": "in_flight", "arrived": "credited", "final": "credited"}.get(name, name)
    blocks = ["1"*64] if name in ("included", "incomplete") else ["1"*64, "2"*64]
    hist.append(dict(at="t", stage=name, status=status, blocks=blocks, **{f: True for f in flags}))
print(json.dumps(dict(origin=1, tx=tx, stage=hist[-1]["stage"], reached=True, status={}, history=hist)))
PY
}
# Change only the history. Keep both the current status and independent
# arrival evidence correct so other checks cannot mask this regression.
for stage in arrived final; do
	pattern=arrival
	mutation=pending
	if [ "$stage" = final ]; then pattern=final; mutation=ok; fi
	answer 1 "$A" 50 credited "$mutation" >"$R/gw-history"
	tracking "$stage" >"$R/track-history"
	( mock_phase=history; wallet; echo "$OUT" ) >"$R/history.json"
	args=(tracking "$R/history.json" 1 "$A" "$pattern" "$R/transfer-1-evidence.json")
	python3 scripts/shard-demo-check.py "${args[@]}" >/dev/null
	python3 - "$R/history.json" <<'PYTHON'
import json, sys
from pathlib import Path
p = Path(sys.argv[1])
v = json.loads(p.read_text())
v["history"][-1]["blocks"][1] = "f"*64
p.write_text(json.dumps(v))
PYTHON
	reject "$stage history with wrong destination block" python3 scripts/shard-demo-check.py "${args[@]}"
	grep -Fq 'history[0]' "$R/rejected" || die "unexpected failure for $stage history"
done

outage() { # gw-up gw-down gw-back track-down track-back bal-back
	answer 1 "$A" 50 credited "$1" >"$R/gw-up"
	local p m
	for p in down back; do
		m=$([ "$p" = down ] && echo "$2" || echo "$3")
		if [ "$m" = ERROR ]; then echo ERROR >"$R/gw-$p"; else answer 1 "$A" 50 credited "$m" >"$R/gw-$p"; fi
	done
	tracking $4 >"$R/track-down"
	tracking $5 >"$R/track-back"
	echo '[[1,"100",1],[2,"50",0]]' >"$R/bal-up"
	echo "$6" >"$R/bal-back"
	cp "$R/gw-up" "$R/reply-1"; mock_phase=up
}
answer 1 "$A" 50 credited pending >"$R/reply-1"
python3 scripts/shard-demo-check.py transfer "$R/reply-1" 1 "$A" 2 50 >"$R/transfer-1-evidence.json"
good_bal='[[1,"100",1],[2,"50",0]]'
outage ok down ok incomplete final "$good_bal"
read_failure_check
echo "ok   read failure: incomplete, no revocation; recovered final in the same blocks"
# The answer while chain 2 is down must be a read failure, nothing else.
for m in ok ERROR down_unknown down_inflight down_conflict down_missing down_source_moved down_source_nonfinal down_final down_recredit down_other_tx down_source_error; do
	outage ok "$m" ok incomplete final "$good_bal"
	reject "chain 2 down answer $m" read_failure_check
done
# Not final before the outage: the check waits for finality first.
outage pending down ok incomplete final "$good_bal"
reject "outage before finality" read_failure_check
# The wallet's own read while chain 2 is down.
for t in 'incomplete!revoked' 'incomplete!revoked!arrivalRevoked' arrived final; do
	outage ok down ok "$t" final "$good_bal"
	reject "wallet while down: $t" read_failure_check
done
# Recovery: same blocks, final, no finality regression or second credit.
for m in moved pending nonfinal_target conflict unverified ERROR; do
	outage ok down "$m" incomplete final "$good_bal"
	reject "recovered answer $m" read_failure_check
done
for t in arrived incomplete 'final!recredited' 'incomplete final' 'final!revoked!arrivalRevoked'; do
	outage ok down ok incomplete "$t" "$good_bal"
	reject "wallet after recovery: $t" read_failure_check
done
outage ok down ok incomplete final '[[1,"100",1],[2,"100",0]]'
reject "second credit on chain 2" read_failure_check
# Error answers are never evidence in the ordinary checks either.
echo ERROR >"$R/reply-1"
reject "transfer error response at finality" verify_transfers final
echo ERROR >"$R/reply-message"
reject "message error response on arrival" track "$A" 0 success

# Restart: final before, same final evidence after, wallet still final.
gw=0
kill() { :; }
wait() { :; }
start_gateway() { :; }
transfer_ids=([1]="$A")
restart() { # gw-before gw-after track-after
	answer 1 "$A" 50 credited "$1" >"$R/gw-up"; cp "$R/gw-up" "$R/reply-1"
	answer 1 "$A" 50 credited "$2" >"$R/gw-back"
	cp "$R/gw-back" "$R/gw-down"
	tracking $3 >"$R/track-back"; cp "$R/track-back" "$R/track-down"
	cp "$R/bal-up" "$R/bal-back"; cp "$R/bal-up" "$R/bal-down"
	mock_phase=up
}
echo "$good_bal" >"$R/bal-up"
restart ok ok final
restart_check
echo "ok   restart: final before and after, same evidence"
restart pending ok final
reject "restart before finality" restart_check
for m in moved pending partial; do
	restart ok "$m" final
	reject "after restart answer $m" restart_check
done
for t in arrived incomplete 'final!recredited'; do
	restart ok ok "$t"
	reject "wallet after restart: $t" restart_check
done
# A later final reply must not erase the first readable regression.
attempts="1 2"
for scenario in recovery restart; do
	if [ "$scenario" = recovery ]; then
		check=read_failure_check
		report="$R/transfer-1-recovered.json"
		outage ok down ok incomplete final "$good_bal"
	else
		check=restart_check
		report="$R/transfer-1-after-restart.json"
		restart ok ok final
	fi
	for mutation in pending partial; do
		answer 1 "$A" 50 credited "$mutation" >"$R/first-back"
		reject "$scenario: $mutation then final" "$check"
		cmp "$R/observed" "$report" || die "lost first regression: $scenario"
	done
	answer 1 "$A" 50 credited down >"$R/first-back"
	"$check"
	[ ! -f "$R/first-back" ] || die "$scenario: retry fixture not consumed"
	echo "ok   $scenario: unreadable then final"
done
completed=1
