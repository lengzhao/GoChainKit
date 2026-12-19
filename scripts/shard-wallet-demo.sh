#!/usr/bin/env bash
# Executable wallet example for a sharded account platform (shard 07,
# account v3: every shard is an independent chain, one key holds an account
# on each, and every transaction names its chain). Starts a fresh local
# network (SHARDS × VALIDATORS, contracts on) and a gateway, then drives
# `gochainkit-wallet account` through:
#   1. platform, per-chain fees (chain 1: 1/3/gas 1, chain 2: 2/5/gas 2),
#      one address, balance and nonce on every chain;
#   2. transfer on chain 1 priced by chain 1; chain 2 untouched;
#   3. offline signing for chain 2 (no network) then submit;
#   4. rejections: missing --shard, a fee below the chain's minimum,
#      duplicate submission, reused nonce, Shard / DstShard changed or Shard
#      dropped after signing, a transaction sent straight to another chain's
#      node (421), a signature under another chain's ID;
#   5. cross-shard transfers to oneself 1 -> 2 and 2 -> 1 (S4 neighbor
#      credit: no relay, claim or second signature; only the source chain
#      charges and advances its nonce; the destination balance grows by the
#      full amount; the gateway verifies the source block reference);
#      chain 2 stopped after the 1 -> 2 transfer is final: incomplete with
#      a destination read error, never a revocation; back: the same final
#      blocks and balances (READ_FAILURE=0 skips, also with QUICK=1);
#   6. Go contract: compile, deploy the same package on chains 1 and 2: one
#      code address (= the wallet's), independent state per chain, fee = gas
#      used × that chain's gas price; redeploying the same code reverts (no
#      upgrade); a reverted call leaves no state; calling an address nobody
#      deployed fails; receipts;
#   7. adjacent contract call: the pingpong contract imports the crosschain
#      library; Ping on chain 1 sends Pong to the same address on chain 2,
#      which executes it K slots later without a second transaction; the
#      gateway tracks the message (source, target, result, finality); a
#      failing Pong is recorded as failed and changes nothing.
# Every step prints the wallet command and its output; the run fails on the
# first unexpected result. Report: $DIR/reports/wallet-demo.json
#
# Two separate budgets for cross-shard --wait: WAIT_TIMEOUT (default 2m)
# covers submission and the source chain's confirmation; OBSERVE_TIMEOUT
# (default 10m) covers tracking afterwards (each hop adds K slots: 4 hops at
# K=30 x 2 s = 240 s before finality).
#
# Environment: DEMO_DIR (default data/wallet-demo), SHARDS (2), VALIDATORS (4),
# GATEWAY_LISTEN (127.0.0.1:28999), P2P_PORT/API_PORT bases, KEEP=1 leaves
# the network running.
# QUICK=1 runs just the account and 1 -> 2 transfer demo in a fresh directory.
# RESTART=0 skips the restart check after the cross-shard transfers.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export PYTHONPATH="$ROOT/scripts${PYTHONPATH:+:$PYTHONPATH}"
DIR=${DEMO_DIR:-$ROOT/data/wallet-demo}
if [ "${QUICK:-0}" = 1 ] && [ -z "${DEMO_DIR:-}" ]; then
	DIR="$(mktemp -d)/demo"
fi
BIN="$DIR/bin"
NETDIR="$DIR/net"
# Both initial shards have activation slot zero. Derive K from the same
# parameters used for init, independently of the gateway's response.
SLOT_SECONDS=2
DELAY_SECONDS=${DELAY_SECONDS:-4}
if ! [[ "$DELAY_SECONDS" =~ ^[0-9]+$ ]]; then echo "invalid DELAY_SECONDS" >&2; exit 1; fi
DELAY_SECONDS=$((10#$DELAY_SECONDS))
if [ "$DELAY_SECONDS" = 0 ]; then DELAY_SECONDS=60; fi # shard.DefaultDelaySeconds
export DEMO_DELAY_SLOTS=$((DELAY_SECONDS / SLOT_SECONDS))
SHARDS=2 # the fee and transfer checks below are written for two chains
VALIDATORS=${VALIDATORS:-4}
GATEWAY_LISTEN=${GATEWAY_LISTEN:-127.0.0.1:28999}
GATEWAY="http://$GATEWAY_LISTEN"
WAIT_TIMEOUT=${WAIT_TIMEOUT:-2m}
OBSERVE_TIMEOUT=${OBSERVE_TIMEOUT:-10m}
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
export SHARDNET_DIR=$NETDIR SHARDNET_BIN=$BIN
NET="$ROOT/scripts/shardnet.sh"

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

echo "== build"
(cd "$ROOT" && go build -o "$BIN/" ./cmd/gochainkit ./cmd/gochainkit-shard ./cmd/gochainkit-wallet)

echo "== network: $SHARDS shards × $VALIDATORS members, contracts on, neighbor delay ${DELAY_SECONDS:-4}s"
"$NET" init --shards "$SHARDS" --validators "$VALIDATORS" --accounts 2 --balance 100coin --contracts --genesis-delay 6s \
	--slot-seconds "$SLOT_SECONDS" --delay-seconds "$DELAY_SECONDS" --fee 1:1:3:1 --fee 2:2:5:2 \
	--p2p-port "${P2P_PORT:-19600}" --api-port "${API_PORT:-18600}"
"$NET" start
"$BIN/gochainkit-shard" gateway --network "$NETDIR/network.json" --listen "$GATEWAY_LISTEN" >"$R/gateway.log" 2>&1 &
gw=$!
for _ in $(seq 100); do
	curl -fsS "$GATEWAY/v1/shards" 2>/dev/null | grep -q '"reachable":true' && ! curl -fsS "$GATEWAY/v1/shards" | grep -q '"reachable":false' && break
	sleep 0.3
done

KEYS="$NETDIR/faucet/keys"
# wallet <command> [flags]: echo the command, run it, keep stdout in $OUT.
wallet() {
	echo "\$ gochainkit-wallet account $*" >&2
	OUT=$("$BIN/gochainkit-wallet" account "$@" --api "$GATEWAY" --keystore "$KEYS") || return 1
	show <<<"$OUT"
}
# show: print JSON with long strings (signed data, code) shortened.
show() { python3 -c 'import json,sys
def cut(v):
    if isinstance(v,dict): return {k:cut(x) for k,x in v.items()}
    if isinstance(v,list): return [cut(x) for x in v]
    if isinstance(v,str) and len(v)>120: return v[:60]+"...(%d chars)"%len(v)
    return v
print(json.dumps(cut(json.load(sys.stdin)),indent=2))'; }
# wallet_fails <pattern> <command> [flags]: the command must fail with pattern.
wallet_fails() {
	local pattern=$1; shift
	echo "\$ gochainkit-wallet account $*   # expected to fail" >&2
	if err=$("$BIN/gochainkit-wallet" account "$@" --api "$GATEWAY" --keystore "$KEYS" 2>&1); then
		die "accepted: $* -> $err"
	fi
	echo "  rejected: $err"
	grep -q -- "$pattern" <<<"$err" || die "unexpected error for $*: $err"
}
field() { python3 -c 'import json,sys; v=json.load(sys.stdin)
for k in sys.argv[1].split("."): v=v[int(k)] if isinstance(v,list) else v[k]
print(v)' "$2" <<<"$1"; }
account_of() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["shards"][0]["faucet"]["accounts"][int(sys.argv[2])][sys.argv[3]])' "$NETDIR/network.json" "$1" "$2"; }
# post_raw <signed file> <expected status prefix>: submit the data of a
# signed file straight to the gateway (bypassing the wallet's own checks),
# so the chain itself must refuse it.
post_raw() {
	local data code
	data=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["data"])' "$1")
	echo "\$ curl -X POST $GATEWAY/v1/transactions   # $(basename "$1")" >&2
	code=$(curl -s -o "$R/raw.json" -w '%{http_code}' -X POST "$GATEWAY/v1/transactions" -H 'Content-Type: application/json' -d "{\"data\":\"$data\"}")
	echo "  HTTP $code $(cat "$R/raw.json")"
	case "$code" in $2*) ;; *) die "$(basename "$1") answered $code, want $2xx" ;; esac
}
# forge <in> <out> <field> <value|null>: change one field of a signed
# transaction without re-signing.
forge() { python3 - "$@" <<'EOF2'
import base64, json, sys
s = json.load(open(sys.argv[1]))
import shard_wire
tx = shard_wire.loads(base64.b64decode(s["data"]))
v = json.loads(sys.argv[4])
target = tx
parents = []
if sys.argv[3] == "DstShard":
    for key in ("Payload", "Input", "Args"):
        parents.append((target, key))
        target = shard_wire.loads(target[key])
if v is None: del target[sys.argv[3]]
else: target[sys.argv[3]] = v
for parent, key in reversed(parents):
    parent[key] = shard_wire.dumps(target)
    target = parent
s["data"] = base64.b64encode(shard_wire.dumps(tx)).decode()
if sys.argv[3] == "Shard" and v is not None: s["shard"] = v
json.dump(s, open(sys.argv[2], "w"))
EOF2
}

A=$(account_of 0 key); AADDR=$(account_of 0 address)   # one key, funded on every chain
B=$(account_of 1 address)
bal() { wallet balance --all --key "$A" >/dev/null; }   # sets $OUT to every chain's account

# Shell arithmetic truncates uint128 balances to signed machine integers.
sum_units() { python3 -c 'import sys; print(sum(map(int, sys.argv[1:])))' "$@"; }

transfer_ids=()
transfer_amounts=()
cross_transfer() {
	local src=$1 dst=$2 amount=$3 fee=$4
	bal; sb=$(field "$OUT" $(( src - 1 )).balance); sn=$(field "$OUT" $(( src - 1 )).nonce); db=$(field "$OUT" $(( dst - 1 )).balance); dn=$(field "$OUT" $(( dst - 1 )).nonce)
	wallet transfer --shard "$src" --dst-shard "$dst" --key "$A" --to "$AADDR" --amount "$amount" --wait \
		--timeout "$WAIT_TIMEOUT" --observe-timeout "$OBSERVE_TIMEOUT"
	[ "$(field "$OUT" submitted.kind)" = call ] && [ "$(field "$OUT" submitted.operation)" = xtransfer ] && [ "$(field "$OUT" submitted.messageID)" = "$(field "$OUT" transfer.status.messageID)" ] && [ "$(field "$OUT" submitted.dstShard)" = "$dst" ] && [ "$(field "$OUT" submitted.fee)" = "$fee" ] || die "$src->$dst transaction"
	[ "$(field "$OUT" transfer.reached)" = True ] && [ "$(field "$OUT" transfer.status.status)" = credited ] && [ "$(field "$OUT" transfer.status.amount)" = "$amount" ] && [ "$(field "$OUT" transfer.status.dst)" = "$dst" ] || die "$src->$dst transfer tracking"
	local tx
	tx=$(field "$OUT" submitted.id)
	transfer_ids[$src]=$tx
	transfer_amounts[$src]=$amount
	python3 -c 'import json,sys; json.dump(json.load(sys.stdin)["transfer"]["status"],sys.stdout)' <<<"$OUT" >"$R/transfer-$src-arrival.json"
	python3 "$ROOT/scripts/shard-demo-check.py" transfer "$R/transfer-$src-arrival.json" "$src" "$tx" "$dst" "$amount" >"$R/transfer-$src-evidence.json" || die "$src->$dst invalid arrival"
	# A first observation may already be final. Keep that baseline across restarts.
	python3 -c 'import json,sys; json.dump(json.load(sys.stdin)["transfer"],sys.stdout)' <<<"$OUT" >"$R/track-$src-arrival.json"
	python3 "$ROOT/scripts/shard-demo-check.py" tracking "$R/track-$src-arrival.json" "$src" "$tx" arrival "$R/transfer-$src-evidence.json" >/dev/null || die "$src->$dst tracking history"
	if [ "$(field "$OUT" transfer.stage)" = final ]; then
		cp "$R/transfer-$src-arrival.json" "$R/transfer-$src-evidence.json.final"
	fi
	bal
	echo "Shard $src: $sb -> $(field "$OUT" $(( src - 1 )).balance) | Shard $dst: $db -> $(field "$OUT" $(( dst - 1 )).balance)"
	[ "$(field "$OUT" $(( src - 1 )).balance)" = "$(sum_units "$sb" "-$amount" "-$fee")" ] && [ "$(field "$OUT" $(( src - 1 )).nonce)" = $((sn + 1)) ] || die "$src->$dst source debit/nonce"
	[ "$(field "$OUT" $(( dst - 1 )).balance)" = "$(sum_units "$db" "$amount")" ] && [ "$(field "$OUT" $(( dst - 1 )).nonce)" = "$dn" ] || die "$src->$dst destination credit/nonce"
	pass "chain $src -> chain $dst: destination balance +$amount verified by transaction, fee $fee only on chain $src, only chain $src's nonce advanced"
}

start_gateway() {
	"$BIN/gochainkit-shard" gateway --network "$NETDIR/network.json" --listen "$GATEWAY_LISTEN" >>"$R/gateway.log" 2>&1 &
	gw=$!
	for _ in $(seq 100); do
		curl -fsS "$GATEWAY/v1/shards" 2>/dev/null | grep -q '"reachable":true' && ! curl -fsS "$GATEWAY/v1/shards" | grep -q '"reachable":false' && break
		sleep 0.3
	done
}
# accounts: balance and nonce per chain of a `balance --all` answer, without
# the snapshot (head) each chain answered at.
accounts() { python3 -c 'import json,sys; print(json.dumps([[a["shard"],a["balance"],a["nonce"]] for a in json.load(sys.stdin)]))' <<<"$1"; }
# Compare normalized evidence, excluding changing head and finality flags.
# Retry transient absence, but never accept a different processing block.
verify_view() {
	local path=$1 file=$2 evidence=$3 phase=$4 kind=$5 got
	shift 5
	for _ in $(seq 300); do
		if curl -fsS "$GATEWAY/$path" >"$file" 2>/dev/null; then
			if got=$(python3 "$ROOT/scripts/shard-demo-check.py" "$kind" "$file" "$@" 2>/dev/null); then
				[ "$got" = "$(cat "$evidence")" ] || die "$path changed processing evidence at $phase ($file)"
				if python3 "$ROOT/scripts/shard-demo-check.py" "$kind" "$file" "$@" --final >/dev/null 2>&1; then
					if [ ! -f "$evidence.final" ]; then cp "$file" "$evidence.final"; fi
					return 0
				fi
				[ ! -f "$evidence.final" ] || die "$path lost finality or hit a lagging replica ($file)"
				[ "$phase" = final ] || return 0
			elif [ -f "$evidence.final" ]; then
				# Retry an unavailable destination, never a contradictory reply.
				python3 "$ROOT/scripts/shard-demo-check.py" unreadable "$file" "$evidence" --final >/dev/null ||
					die "$path invalid response after finality ($file)"
			fi
		fi
		sleep 1
	done
	die "$path did not prove $phase (last response in $file)"
}

verify_transfers() {
	local src tx
	for src in "${!transfer_ids[@]}"; do
		tx=${transfer_ids[$src]}
		verify_view "v1/transfers/$src/$tx" "$R/transfer-$src-$1.json" "$R/transfer-$src-evidence.json" "$1" transfer "$src" "$tx" "$((3-src))" "${transfer_amounts[$src]}"
	done
}

# members_of <shard>: member names of one chain in network.json.
members_of() { python3 -c 'import json,sys
print(" ".join(n["member"] for s in json.load(open(sys.argv[1]))["shards"] if s["id"]==int(sys.argv[2]) for n in s["nodes"]))' "$NETDIR/network.json" "$1"; }

# read_failure_check: once the 1 -> 2 transfer is final, stop every member of
# chain 2. The gateway must answer incomplete with a read error on the
# destination hop only, the source hop still verified and final in its
# block (shard-demo-check.py unreadable); the wallet must show incomplete,
# never a revocation. An answer that still proves the same final credit only
# means the stop has not taken effect yet; anything else (unknown, pending,
# conflict, another block, a credit, finality lost) fails at once. Once chain
# 2 is back, the transfer must prove the same processing blocks and finality
# again, a fresh wallet read must be final without revocation or re-credit,
# and no balance may change (no second credit).
read_failure_check() {
	local tx=${transfer_ids[1]} amount=${transfer_amounts[1]} ev="$R/transfer-1-evidence.json" down="$R/transfer-1-unreadable" bals ok=
	verify_view "v1/transfers/1/$tx" "$R/transfer-1-before-outage.json" "$ev" final transfer 1 "$tx" 2 "$amount"
	bal; bals=$(accounts "$OUT")
	"$NET" stop $(members_of 2) >/dev/null
	for _ in $(seq 60); do
		if curl -fsS "$GATEWAY/v1/transfers/1/$tx" >"$down.json" 2>/dev/null; then
			if python3 "$ROOT/scripts/shard-demo-check.py" unreadable "$down.json" "$ev" --final >"$down-evidence.json" 2>"$down.err"; then
				ok=1
				break
			fi
			python3 "$ROOT/scripts/shard-demo-check.py" transfer "$down.json" 1 "$tx" 2 "$amount" --final 2>/dev/null | cmp -s - "$ev" ||
				die "chain 2 down: neither a read failure nor the same final credit: $(cat "$down.err") ($down.json)"
		fi
		sleep 1
	done
	[ -n "$ok" ] || die "chain 2 down: the gateway never reported the destination read failure ($down.json)"
	wallet track --origin 1 --id "$tx" || die "chain 2 down: wallet track failed"
	echo "$OUT" >"$R/track-1-unreadable.json"
	python3 "$ROOT/scripts/shard-demo-check.py" tracking "$R/track-1-unreadable.json" 1 "$tx" incomplete "$ev" >/dev/null ||
		die "chain 2 down: wallet did not report a plain incomplete"
	"$NET" start $(members_of 2) >/dev/null
	verify_view "v1/transfers/1/$tx" "$R/transfer-1-recovered.json" "$ev" final transfer 1 "$tx" 2 "$amount"
	wallet track --origin 1 --id "$tx" || die "chain 2 back: wallet track failed"
	echo "$OUT" >"$R/track-1-recovered.json"
	python3 "$ROOT/scripts/shard-demo-check.py" tracking "$R/track-1-recovered.json" 1 "$tx" final "$ev" >/dev/null ||
		die "chain 2 back: wallet read is not final (finality regressed)"
	for _ in $(seq 60); do
		if bal 2>/dev/null && [ "$(accounts "$OUT")" = "$bals" ]; then
			pass "chain 2 down: incomplete with a destination read error, no revocation; back: same final blocks, same balances (no second credit)"
			return 0
		fi
		sleep 1
	done
	die "chain 2 back: balances changed or unavailable (second credit?)"
}

# restart_check: every transfer is final before the restart; after it the
# same evidence becomes final again and a fresh wallet read of each is final
# without revocation or re-credit (no finality regression, no double credit).
restart_check() {
	local bals src
	verify_transfers final
	bal; bals=$(accounts "$OUT")
	kill "$gw" 2>/dev/null || true; wait "$gw" 2>/dev/null || true
	"$NET" stop >/dev/null
	"$NET" start >/dev/null
	start_gateway
	verify_transfers after-restart
	verify_transfers final
	for src in "${!transfer_ids[@]}"; do
		wallet track --origin "$src" --id "${transfer_ids[$src]}" || die "wallet track $src after restart"
		echo "$OUT" >"$R/track-$src-after-restart.json"
		python3 "$ROOT/scripts/shard-demo-check.py" tracking "$R/track-$src-after-restart.json" "$src" "${transfer_ids[$src]}" final "$R/transfer-$src-evidence.json" >/dev/null ||
			die "transfer $src finality regressed after restart"
	done
	for _ in $(seq 60); do
		if bal 2>/dev/null && [ "$(accounts "$OUT")" = "$bals" ]; then
			pass "restart preserved both transfer views and balances, still final"
			return 0
		fi
		sleep 1
	done
	die "balances changed or unavailable across restart"
}

echo; echo "== 1. platform, per-chain fees, one address on every chain"
for _ in $(seq 60); do "$BIN/gochainkit-wallet" account balance --all --api "$GATEWAY" --keystore "$KEYS" --key "$A" >/dev/null 2>&1 && break; sleep 1; done
wallet platform --out "$DIR/platform.json"
# Anchor message IDs to the local network, independently of the gateway.
DEMO_PLATFORM_ID=$(field "$(cat "$NETDIR/network.json")" platformId)
[ "$DEMO_PLATFORM_ID" = "$(field "$(cat "$DIR/platform.json")" platform)" ] || die "gateway platform differs from network.json"
export DEMO_PLATFORM_ID
wallet fees --all
[ "$(field "$OUT" 0.fees.transfer)" = 1 ] && [ "$(field "$OUT" 1.fees.crossTransfer)" = 5 ] && [ "$(field "$OUT" 1.fees.gasPrice)" = 2 ] || die "fee tables"
wallet address --key "$A"
wallet balance --all --key "$A"
before0=$(field "$OUT" 0.balance); before1=$(field "$OUT" 1.balance)
pass "platform, per-chain fees, balance and nonce per chain"

if [ "${QUICK:-0}" = 1 ]; then
	cross_transfer 1 2 18446744073709551616 3
	if [ "${READ_FAILURE:-1}" = 1 ]; then read_failure_check; fi
	if [ "${RESTART:-1}" = 1 ]; then restart_check; fi
	verify_transfers final
	pass "forward transfer finalized in the original processing blocks"
	echo "$OUT" >"$R/balances.json"
	echo "Quick demo complete. Final balances: $R/balances.json"
	exit 0
fi

echo; echo "== 2. transfer on chain 1, priced by chain 1 (no --fee)"
wallet transfer --shard 1 --key "$A" --to "$B" --amount 100 --wait
[ "$(field "$OUT" submitted.fee)" = 1 ] && [ "$(field "$OUT" receipt.status)" = success ] || die "chain 1 quote / receipt"
wallet balance --all --key "$A"
[ "$(field "$OUT" 0.balance)" = "$(sum_units "$before0" -101)" ] && [ "$(field "$OUT" 0.nonce)" = 1 ] || die "chain 1 balance/nonce"
[ "$(field "$OUT" 1.balance)" = "$before1" ] && [ "$(field "$OUT" 1.nonce)" = 0 ] || die "chain 2 changed"
pass "transfer on chain 1 at chain 1's fee 1; chain 2 account untouched"

echo; echo "== 3. offline signing for chain 2, then submit"
wallet transfer --shard 2 --key "$A" --to "$B" --amount 7 --offline --platform "$DIR/platform.json" --nonce 1
[ "$(field "$OUT" fee)" = 2 ] || die "chain 2 quote"
echo "$OUT" >"$DIR/c1-n1.json"
wallet submit --file "$DIR/c1-n1.json" --wait
pass "offline signed chain-2 transfer at chain 2's fee 2 confirmed"

echo; echo "== 4. rejections"
wallet_fails "--shard required" transfer --key "$A" --to "$B" --amount 1
wallet_fails "below chain 2's minimum 2" transfer --shard 2 --key "$A" --to "$B" --amount 1 --fee 1
wallet_fails "below chain 1's minimum 3" transfer --shard 1 --dst-shard 2 --key "$A" --to "$B" --amount 1 --fee 2
wallet_fails "duplicate transaction" submit --file "$DIR/c1-n1.json"
wallet transfer --shard 2 --key "$A" --to "$B" --amount 9 --offline --platform "$DIR/platform.json" --nonce 1
echo "$OUT" >"$DIR/c1-n1-reuse.json"
wallet_fails "HTTP 422" submit --file "$DIR/c1-n1-reuse.json"
pass "missing chain, underpriced fee, duplicate transaction and reused nonce rejected"

wallet transfer --shard 1 --key "$A" --to "$B" --amount 9 --offline --platform "$DIR/platform.json" --nonce 2
echo "$OUT" >"$DIR/c0-n2.json"
forge "$DIR/c0-n2.json" "$DIR/c0-n2-shard1.json" Shard 2
post_raw "$DIR/c0-n2-shard1.json" 4
forge "$DIR/c0-n2.json" "$DIR/c0-n2-noshard.json" Shard null
post_raw "$DIR/c0-n2-noshard.json" 4
node1=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["shards"][1]["nodes"][0]["api"])' "$NETDIR/network.json")
echo "\$ curl -X POST $node1/v1/transactions   # chain-1 transaction straight to a chain-2 node" >&2
code=$(curl -s -o "$R/misdirected.json" -w '%{http_code}' -X POST "$node1/v1/transactions" -H 'Content-Type: application/json' \
	-d "{\"data\":\"$(field "$(cat "$DIR/c0-n2.json")" data)\"}")
cat "$R/misdirected.json"; echo
[ "$code" = 421 ] && grep -q '"wrong_shard"' "$R/misdirected.json" || die "misdirected transaction answered $code"
python3 - "$DIR/platform.json" "$DIR/platform-swapped.json" <<'EOF2'
import json, sys
p = json.load(open(sys.argv[1]))
p["shards"][0]["chain"], p["shards"][1]["chain"] = p["shards"][1]["chain"], p["shards"][0]["chain"]
json.dump(p, open(sys.argv[2], "w"))
EOF2
wallet transfer --shard 1 --key "$A" --to "$B" --amount 9 --offline --platform "$DIR/platform-swapped.json" --nonce 2
echo "$OUT" >"$DIR/c0-n2-wrongchain.json"
post_raw "$DIR/c0-n2-wrongchain.json" 4
wallet transfer --shard 1 --dst-shard 2 --key "$A" --to "$AADDR" --amount 5 --offline --platform "$DIR/platform.json" --nonce 2
echo "$OUT" >"$DIR/x-n2.json"
forge "$DIR/x-n2.json" "$DIR/x-n2-dst.json" DstShard 1
post_raw "$DIR/x-n2-dst.json" 4
pass "Shard changed or dropped, DstShard changed, misdirected (421) and wrong-chain signatures rejected by the chains"
wallet submit --file "$DIR/c0-n2.json" --wait
pass "the genuine chain-1 nonce-2 transaction still confirms"

echo; echo "== 5. cross-shard to oneself both ways (neighbor credit, explicit chain 1)"
cross_transfer 1 2 18446744073709551616 3
if [ "${READ_FAILURE:-1}" = 1 ]; then read_failure_check; fi
cross_transfer 2 1 20 5
if [ "${RESTART:-1}" = 1 ]; then restart_check; fi
verify_transfers final
pass "both directions finalized in the original processing blocks"

echo; echo "== 6. the same contract on two chains: one code address, separate state"
wallet compile --source "$ROOT/examples/contracts/counter.contract" --out "$DIR/counter.pkg"
declare -a C
for s in 1 2; do
	wallet deploy --shard "$s" --key "$A" --package "$DIR/counter.pkg" --gas 15000000 --wait --timeout 5m
	C[$s]=$(field "$OUT" submitted.contract)
	[ "$(field "$OUT" receipt.status)" = success ] || die "deploy on chain $s failed"
	[ "$(field "$OUT" receipt.contract)" = "contract_${C[$s]}" ] || die "chain $s address differs from the wallet's"
	price=$s
	[ "$(field "$OUT" submitted.fee)" = $((15000000 * price)) ] && [ "$(field "$OUT" receipt.fee)" = $(( $(field "$OUT" receipt.gasUsed) * price )) ] || die "chain $s gas price"
done
[ "${C[1]}" = "${C[2]}" ] || die "one package got two addresses: ${C[1]} ${C[2]}"
CTR=${C[1]}
pass "deployed on chains 1 and 2 at the same code address ${CTR:0:12}…, charged gas × 1 and gas × 2"
wallet deploy --shard 1 --key "$A" --package "$DIR/counter.pkg" --gas 15000000 --wait --timeout 5m
[ "$(field "$OUT" receipt.status)" = revert ] || die "same code deployed twice on chain 1"
pass "redeploying the same code on chain 1 reverts: no upgrade or replacement"
wallet call --shard 1 --key "$A" --contract "$CTR" --function Incr --arg int64:5 --gas 2000000 --result int64 --wait --timeout 5m
[ "$(field "$OUT" receipt.result)" = 5 ] || die "chain 1 Incr(5)"
wallet call --shard 2 --key "$A" --contract "$CTR" --function Incr --arg int64:7 --gas 2000000 --result int64 --wait --timeout 5m
[ "$(field "$OUT" receipt.result)" = 7 ] || die "chain 2 Incr(7)"
wallet call --shard 1 --key "$A" --contract "$CTR" --function Fail --arg int64:99 --gas 2000000 --wait
[ "$(field "$OUT" receipt.status)" = revert ] || die "Fail did not revert"
wallet call --shard 1 --key "$A" --contract "$CTR" --function Count --gas 2000000 --result int64 --wait
[ "$(field "$OUT" receipt.result)" = 5 ] || die "reverted call leaked state or chains mixed"
id=$(field "$OUT" submitted.id)
wallet call --shard 2 --key "$A" --contract "$CTR" --function Count --gas 2000000 --result int64 --wait
[ "$(field "$OUT" receipt.result)" = 7 ] || die "chain 2 state"
pass "same address, independent state: chain 1 counts 5, chain 2 counts 7"
NOWHERE=$(printf 'f%.0s' $(seq 64))   # a code address no package here hashes to
wallet call --shard 2 --key "$A" --contract "$NOWHERE" --function Count --gas 2000000 --wait
[ "$(field "$OUT" receipt.status)" = revert ] || die "call to an undeployed address succeeded"
wallet receipt --id "$id" --shard 1 --result int64
wallet tx --id "$id"
pass "calling an address nobody deployed fails; reverted call without state change; receipts"

echo; echo "== 7. adjacent contract call 1 -> 2 (crosschain library, no second transaction)"
wallet compile --source "$ROOT/examples/contracts/pingpong.contract" --out "$DIR/pingpong.pkg"
for s in 1 2; do
	wallet deploy --shard "$s" --key "$A" --package "$DIR/pingpong.pkg" --gas 15000000 --wait --timeout 5m
	[ "$(field "$OUT" receipt.status)" = success ] || die "pingpong deploy on chain $s"
	P[$s]=$(field "$OUT" submitted.contract)
done
PP=${P[1]}
[ "${P[2]}" = "$PP" ] || die "pingpong addresses differ"
wallet call --shard 2 --key "$A" --contract "$PP" --function Shard --gas 2000000 --result uint64 --wait --timeout 5m
[ "$(field "$OUT" receipt.result)" = 2 ] || die "crosschain.ShardID on chain 2"
# track <tx> <seq> <want>: poll the gateway until the message reaches want.
track() {
	local st
	for _ in $(seq 300); do
		curl -fsS "$GATEWAY/v1/messages/1/$1/$2" >"$R/message.json" 2>/dev/null || true
		st=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("status",""))' "$R/message.json" 2>/dev/null || true)
		if [ "$st" = "$3" ]; then
			echo "\$ curl $GATEWAY/v1/messages/1/$1/$2" >&2; show <"$R/message.json"
			# The status word is not enough: same message, target, consistent
			# result and verified hops (shard-demo-check.py).
			python3 "$ROOT/scripts/shard-demo-check.py" message "$R/message.json" 1 "$1" "$2" 2 "contract_$PP" "$3" >"$R/message-$1-$2-evidence.json" || die "message $1/$2 answer does not prove $3"
			return 0
		fi
		case "$st" in success|failed) die "message $1/$2 is $st, want $3" ;; esac
		sleep 1
	done
	die "message $1/$2 never reached $3 (last: $(cat "$R/message.json"))"
}
wallet call --shard 1 --key "$A" --contract "$PP" --function Ping --arg uint64:2 --arg int64:11 --gas 2000000 --result string --wait --timeout 5m
[ "$(field "$OUT" receipt.status)" = success ] || die "Ping on chain 1"
ping=$(field "$OUT" submitted.id)
sent_id=$(field "$OUT" receipt.result)
track "$ping" 0 success
M=$(cat "$R/message.json")
[ -n "$sent_id" ] && [ "$(field "$M" id)" = "$sent_id" ] || die "Send returned an inconsistent MessageID"
[ "$(field "$M" dst)" = 2 ] && [ "$(field "$M" contract)" = "contract_$PP" ] && [ "$(field "$M" result.status)" = success ] || die "message identity/result"
wallet call --shard 2 --key "$A" --contract "$PP" --function Pongs --gas 2000000 --result int64 --wait --timeout 5m
[ "$(field "$OUT" receipt.result)" = 11 ] || die "chain 2 did not execute Pong(11)"
wallet call --shard 1 --key "$A" --contract "$PP" --function Pongs --gas 2000000 --result int64 --wait --timeout 5m
[ "$(field "$OUT" receipt.result)" = 0 ] || die "chain 1 state changed by its own Ping"
pass "Ping on chain 1 executed Pong(11) on chain 2 at the same address; chain 1 state untouched"
wallet call --shard 1 --key "$A" --contract "$PP" --function Ping --arg uint64:2 --arg int64:-1 --gas 2000000 --wait --timeout 5m
[ "$(field "$OUT" receipt.status)" = success ] || die "second Ping failed on chain 1 itself: no message was sent"
bad=$(field "$OUT" submitted.id)
track "$bad" 0 failed
cp "$R/message.json" "$R/pong-failed.json"
wallet call --shard 2 --key "$A" --contract "$PP" --function Pongs --gas 2000000 --result int64 --wait --timeout 5m
[ "$(field "$OUT" receipt.result)" = 11 ] || die "failed Pong changed state"
wallet call --shard 2 --key "$A" --contract "$PP" --function Pong --arg int64:1 --gas 2000000 --wait --timeout 5m
[ "$(field "$OUT" receipt.status)" = revert ] || die "a user called the cross-chain entry point"
pass "failing target call recorded as failed without state change; users cannot call Pong directly"
verify_view "v1/messages/1/$ping/0" "$R/ping-final.json" "$R/message-$ping-0-evidence.json" final message 1 "$ping" 0 2 "contract_$PP" success
verify_view "v1/messages/1/$bad/0" "$R/pong-failed-final.json" "$R/message-$bad-0-evidence.json" final message 1 "$bad" 0 2 "contract_$PP" failed
pass "successful and failed calls finalized in their original processing blocks"

if [ "${FULL_CHECK:-0}" = 1 ]; then
	python3 "$ROOT/scripts/shardnet-convergence.py" "$NETDIR/network.json" | tee "$R/convergence.txt"
	pass "all full replicas advanced finality and agreed on a new finalized block per shard"
fi

printf '{"shards":%s,"validators":%s,"steps":[%s]}\n' "$SHARDS" "$VALIDATORS" "$(IFS=,; echo "${steps[*]}")" >"$R/wallet-demo.json"
echo; echo "all wallet checks passed; report $R/wallet-demo.json"
