#!/usr/bin/env bash
# Exercise the demo's real polling and evidence comparisons offline.
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$PWD
R=$(mktemp -d)
trap 'rm -rf "$R"' EXIT
GATEWAY=mock
export DEMO_DELAY_SLOTS=2
export DEMO_PLATFORM_ID=$(printf '11%.0s' {1..32})
PP=pp
die() { echo "FAIL $*" >&2; exit 1; }
show() { cat >/dev/null; }
# One polling attempt per case. A timeout must reject a nonfinal response.
seq() { echo 1; }
sleep() { :; }
eval "$(awk '/^(verify_view|verify_transfers|track)\(\) \{/,/^\}/' scripts/shard-wallet-demo.sh)"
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
print(json.dumps(v))
PY
}
curl() {
	local url=$2 src
	for src in "${!transfer_ids[@]}"; do
		if [ "$url" = "mock/v1/transfers/$src/${transfer_ids[$src]}" ]; then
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
