#!/usr/bin/env bash
# Executable wallet example for a sharded account platform (shard 07,
# account v3: every shard is an independent chain, one key holds an account
# on each, and every transaction names its chain). Starts a fresh local
# network (SHARDS × VALIDATORS, contracts on) and a gateway, then drives
# `gochainkit-wallet account` through:
#   1. platform, one address, balance and nonce on every chain;
#   2. transfer on chain 0 (signed once for the named chain); chain 1 untouched;
#   3. offline signing for chain 1 (no network) then submit;
#   4. rejections: missing --shard, duplicate submission, reused nonce,
#      Shard or DstShard changed after signing, a transaction sent straight
#      to another chain's node (421), a signature under another chain's ID;
#   5. cross-shard transfer to oneself 0 -> 1 (source debit, only chain 0's
#      nonce advances);
#   6. Go contract: compile, deploy the same package on chains 0 and 1
#      (independent addresses, no salt search), independent calls, reverted
#      call leaves no state, receipts.
# Every step prints the wallet command and its output; the run fails on the
# first unexpected result. Report: $DIR/reports/wallet-demo.json
#
# Environment: DEMO_DIR (default data/wallet-demo), SHARDS (2), VALIDATORS (4),
# GATEWAY_LISTEN (127.0.0.1:28999), P2P_PORT/API_PORT bases, KEEP=1 leaves
# the network running.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
DIR=${DEMO_DIR:-$ROOT/data/wallet-demo}
BIN="$DIR/bin"
NETDIR="$DIR/net"
SHARDS=${SHARDS:-2}
VALIDATORS=${VALIDATORS:-4}
GATEWAY_LISTEN=${GATEWAY_LISTEN:-127.0.0.1:28999}
GATEWAY="http://$GATEWAY_LISTEN"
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

echo "== network: $SHARDS shards × $VALIDATORS members, contracts on"
"$NET" init --shards "$SHARDS" --validators "$VALIDATORS" --accounts 2 --contracts --genesis-delay 6s \
	--p2p-port "${P2P_PORT:-29600}" --api-port "${API_PORT:-28600}"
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
	OUT=$("$BIN/gochainkit-wallet" account "$@" --api "$GATEWAY" --keystore "$KEYS")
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
# forge <in> <out> <field> <value|null>: change one field of a signed
# transaction without re-signing.
forge() { python3 - "$@" <<'EOF2'
import base64, json, sys
s = json.load(open(sys.argv[1]))
tx = json.loads(base64.b64decode(s["data"]))
v = json.loads(sys.argv[4])
if v is None: tx.pop(sys.argv[3], None)
else: tx[sys.argv[3]] = v
s["data"] = base64.b64encode(json.dumps(tx, separators=(",", ":")).encode()).decode()
if sys.argv[3] == "Shard" and v is not None: s["shard"] = v
json.dump(s, open(sys.argv[2], "w"))
EOF2
}

A=$(account_of 0 key); AADDR=$(account_of 0 address)   # one key, funded on every chain
B=$(account_of 1 address)

echo; echo "== 1. platform, one address, every chain"
for _ in $(seq 60); do "$BIN/gochainkit-wallet" account balance --all --api "$GATEWAY" --keystore "$KEYS" --key "$A" >/dev/null 2>&1 && break; sleep 1; done
wallet platform --out "$DIR/platform.json"
wallet address --key "$A"
wallet balance --all --key "$A"
before0=$(field "$OUT" 0.balance); before1=$(field "$OUT" 1.balance)
pass "platform, address, balance and nonce per chain"

echo; echo "== 2. transfer on chain 0"
wallet transfer --shard 0 --key "$A" --to "$B" --amount 100 --fee 1 --wait
[ "$(field "$OUT" receipt.transfer)" = True ] || die "no transfer receipt"
wallet balance --all --key "$A"
[ "$(field "$OUT" 0.balance)" = $((before0 - 101)) ] && [ "$(field "$OUT" 0.nonce)" = 1 ] || die "chain 0 balance/nonce"
[ "$(field "$OUT" 1.balance)" = "$before1" ] && [ "$(field "$OUT" 1.nonce)" = 0 ] || die "chain 1 changed"
pass "transfer on chain 0; chain 1 account untouched"

echo; echo "== 3. offline signing for chain 1, then submit"
wallet transfer --shard 1 --key "$A" --to "$B" --amount 7 --fee 1 --offline --platform "$DIR/platform.json" --nonce 1
echo "$OUT" >"$DIR/c1-n1.json"
wallet submit --file "$DIR/c1-n1.json" --wait
pass "offline signed chain-1 transfer confirmed"

echo; echo "== 4. rejections"
wallet_fails "--shard required" transfer --key "$A" --to "$B" --amount 1
wallet_fails "duplicate transaction" submit --file "$DIR/c1-n1.json"
wallet transfer --shard 1 --key "$A" --to "$B" --amount 9 --fee 1 --offline --platform "$DIR/platform.json" --nonce 1
echo "$OUT" >"$DIR/c1-n1-reuse.json"
wallet_fails "HTTP 422" submit --file "$DIR/c1-n1-reuse.json"
pass "missing chain, duplicate transaction and reused nonce rejected"

wallet transfer --shard 0 --key "$A" --to "$B" --amount 9 --fee 1 --offline --platform "$DIR/platform.json" --nonce 2
echo "$OUT" >"$DIR/c0-n2.json"
forge "$DIR/c0-n2.json" "$DIR/c0-n2-shard1.json" Shard 1
wallet_fails "HTTP 4" submit --file "$DIR/c0-n2-shard1.json"
forge "$DIR/c0-n2.json" "$DIR/c0-n2-noshard.json" Shard null
wallet_fails "HTTP 4" submit --file "$DIR/c0-n2-noshard.json"
node1=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["shards"][1]["nodes"][0]["api"])' "$NETDIR/network.json")
echo "\$ curl -X POST $node1/v1/transactions   # chain-0 transaction straight to a chain-1 node" >&2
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
wallet transfer --shard 0 --key "$A" --to "$B" --amount 9 --fee 1 --offline --platform "$DIR/platform-swapped.json" --nonce 2
echo "$OUT" >"$DIR/c0-n2-wrongchain.json"
wallet_fails "HTTP 4" submit --file "$DIR/c0-n2-wrongchain.json"
wallet transfer --shard 0 --dst-shard 1 --key "$A" --to "$AADDR" --amount 5 --fee 1 --offline --platform "$DIR/platform.json" --nonce 2
echo "$OUT" >"$DIR/x-n2.json"
forge "$DIR/x-n2.json" "$DIR/x-n2-dst.json" DstShard 0
wallet_fails "HTTP 4" submit --file "$DIR/x-n2-dst.json"
pass "Shard/DstShard changed after signing, misdirected (421) and wrong-chain signatures rejected"
wallet submit --file "$DIR/c0-n2.json" --wait
pass "the genuine chain-0 nonce-2 transaction still confirms"

echo; echo "== 5. cross-shard transfer to oneself, chain 0 -> chain 1"
wallet balance --all --key "$A"
b0=$(field "$OUT" 0.balance); n1=$(field "$OUT" 1.nonce)
wallet transfer --shard 0 --dst-shard 1 --key "$A" --to "$AADDR" --amount 50 --fee 1 --wait
[ "$(field "$OUT" submitted.kind)" = xtransfer ] && [ "$(field "$OUT" submitted.dstShard)" = 1 ] || die "not a cross-shard transfer"
wallet balance --all --key "$A"
[ "$(field "$OUT" 0.balance)" = $((b0 - 51)) ] && [ "$(field "$OUT" 0.nonce)" = 3 ] && [ "$(field "$OUT" 1.nonce)" = "$n1" ] || die "source debit / nonce"
pass "cross-shard to self: chain 0 debited, only chain 0's nonce advanced (arrival on chain 1 is S4)"

echo; echo "== 6. the same contract on two chains"
wallet compile --source "$ROOT/examples/contracts/counter.contract" --out "$DIR/counter.pkg"
declare -a C
for s in 0 1; do
	wallet deploy --shard "$s" --key "$A" --package "$DIR/counter.pkg" --gas 15000000 --wait --timeout 5m
	C[$s]=$(field "$OUT" submitted.contract)
	[ "$(field "$OUT" receipt.contract.status)" = success ] || die "deploy on chain $s failed"
	[ "$(field "$OUT" receipt.contract.contract)" = "contract_${C[$s]}" ] || die "chain $s address differs from the wallet's"
done
[ "${C[0]}" != "${C[1]}" ] || die "both chains derived one address"
pass "deployed on chain 0 (${C[0]:0:12}…) and chain 1 (${C[1]:0:12}…)"
wallet call --shard 0 --key "$A" --contract "${C[0]}" --function Incr --arg int64:5 --gas 2000000 --result int64 --wait
[ "$(field "$OUT" receipt.result)" = 5 ] || die "chain 0 Incr(5)"
wallet call --shard 1 --key "$A" --contract "${C[1]}" --function Incr --arg int64:7 --gas 2000000 --result int64 --wait
[ "$(field "$OUT" receipt.result)" = 7 ] || die "chain 1 Incr(7)"
wallet call --shard 0 --key "$A" --contract "${C[0]}" --function Fail --arg int64:99 --gas 2000000 --wait
[ "$(field "$OUT" receipt.contract.status)" = revert ] || die "Fail did not revert"
wallet call --shard 0 --key "$A" --contract "${C[0]}" --function Count --gas 2000000 --result int64 --wait
[ "$(field "$OUT" receipt.result)" = 5 ] || die "reverted call leaked state or chains mixed"
id=$(field "$OUT" submitted.id)
wallet call --shard 1 --key "$A" --contract "${C[1]}" --function Count --gas 2000000 --result int64 --wait
[ "$(field "$OUT" receipt.result)" = 7 ] || die "chain 1 state"
wallet call --shard 1 --key "$A" --contract "${C[0]}" --function Count --gas 2000000 --wait
[ "$(field "$OUT" receipt.contract.status)" != success ] || die "chain 1 ran chain 0's contract"
wallet receipt --id "$id" --shard 0 --result int64
wallet tx --id "$id"
pass "independent contract state per chain, reverted call without state change, receipts"

printf '{"shards":%s,"validators":%s,"steps":[%s]}\n' "$SHARDS" "$VALIDATORS" "$(IFS=,; echo "${steps[*]}")" >"$R/wallet-demo.json"
echo; echo "all wallet checks passed; report $R/wallet-demo.json"
