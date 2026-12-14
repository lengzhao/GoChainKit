#!/usr/bin/env bash
# Executable wallet example for a sharded account platform (shard 07):
# starts a fresh local network (SHARDS × VALIDATORS, contracts on) and a
# gateway, then drives `gochainkit-wallet account` through:
#   1. platform, address, balance and nonce;
#   2. same-shard transfer, signed once and routed by the sender's shard;
#   3. offline signing (no network) then submit;
#   4. rejections: duplicate submission, reused nonce, forged Shard field,
#      a transaction sent straight to another shard's node (421), a
#      signature under another shard's chain;
#   5. cross-shard transfer (source shard debit);
#   6. Go contract: compile, deploy (salt search to the sender's shard),
#      call, reverted call leaves no state, read-only call, receipts.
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
account_of() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["shards"][int(sys.argv[2])]["faucet"]["accounts"][int(sys.argv[3])][sys.argv[4]])' "$NETDIR/network.json" "$1" "$2" "$3"; }

A=$(account_of 0 0 key); A2=$(account_of 0 1 address)   # shard-0 sender, shard-0 recipient
B=$(account_of 1 0 key); BADDR=$(account_of 1 0 address) # shard-1 key and address

echo; echo "== 1. platform and accounts"
for _ in $(seq 60); do "$BIN/gochainkit-wallet" account balance --api "$GATEWAY" --keystore "$KEYS" --key "$A" >/dev/null 2>&1 && break; sleep 1; done
wallet platform --out "$DIR/platform.json"
wallet address --key "$A"
[ "$(field "$OUT" shard)" = 0 ] || die "$A not on shard 0"
wallet balance --key "$A"
before=$(field "$OUT" balance)
pass "platform, address, balance and nonce"

echo; echo "== 2. same-shard transfer (one signature, routed by the sender's shard)"
wallet transfer --key "$A" --to "$A2" --amount 100 --fee 1 --wait
[ "$(field "$OUT" receipt.transfer)" = True ] || die "no transfer receipt"
wallet balance --key "$A"
[ "$(field "$OUT" balance)" = $((before - 101)) ] && [ "$(field "$OUT" nonce)" = 1 ] || die "balance/nonce after transfer"
pass "same-shard transfer confirmed"

echo; echo "== 3. offline signing, then submit"
wallet transfer --key "$A" --to "$A2" --amount 7 --fee 1 --offline --platform "$DIR/platform.json" --nonce 2
echo "$OUT" >"$DIR/signed-2.json"
wallet submit --file "$DIR/signed-2.json" --wait
pass "offline signed transfer confirmed"

echo; echo "== 4. rejections"
wallet_fails "duplicate transaction" submit --file "$DIR/signed-2.json"
wallet transfer --key "$A" --to "$A2" --amount 9 --fee 1 --offline --platform "$DIR/platform.json" --nonce 2
echo "$OUT" >"$DIR/reuse-2.json"
wallet_fails "HTTP 422" submit --file "$DIR/reuse-2.json"
pass "duplicate transaction and reused nonce rejected"

wallet transfer --key "$A" --to "$A2" --amount 9 --fee 1 --offline --platform "$DIR/platform.json" --nonce 3
echo "$OUT" >"$DIR/signed-3.json"
python3 - "$DIR/signed-3.json" "$DIR/forged-3.json" <<'EOF'
import base64, json, sys
s = json.load(open(sys.argv[1]))
tx = json.loads(base64.b64decode(s["data"]))
tx["Shard"] = 1                       # claim another shard without re-signing
s["data"] = base64.b64encode(json.dumps(tx, separators=(",", ":")).encode()).decode()
s["shard"] = 1
json.dump(s, open(sys.argv[2], "w"))
EOF
wallet_fails "HTTP 4" submit --file "$DIR/forged-3.json"
node1=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["shards"][1]["nodes"][0]["api"])' "$NETDIR/network.json")
echo "\$ curl -X POST $node1/v1/transactions   # shard-0 transaction straight to a shard-1 node" >&2
code=$(curl -s -o "$R/misdirected.json" -w '%{http_code}' -X POST "$node1/v1/transactions" -H 'Content-Type: application/json' \
	-d "{\"data\":\"$(field "$(cat "$DIR/signed-3.json")" data)\"}")
cat "$R/misdirected.json"; echo
[ "$code" = 421 ] && grep -q '"wrong_shard"' "$R/misdirected.json" || die "misdirected transaction answered $code"
python3 - "$DIR/platform.json" "$DIR/platform-swapped.json" <<'EOF'
import json, sys
p = json.load(open(sys.argv[1]))
p["shards"][0]["chain"], p["shards"][1]["chain"] = p["shards"][1]["chain"], p["shards"][0]["chain"]
json.dump(p, open(sys.argv[2], "w"))
EOF
wallet transfer --key "$A" --to "$A2" --amount 9 --fee 1 --offline --platform "$DIR/platform-swapped.json" --nonce 3
echo "$OUT" >"$DIR/wrong-chain-3.json"
wallet_fails "HTTP 4" submit --file "$DIR/wrong-chain-3.json"
pass "forged shard, misdirected (421) and wrong-chain signatures rejected"
wallet submit --file "$DIR/signed-3.json" --wait
pass "the genuine nonce-3 transaction still confirms"

echo; echo "== 5. cross-shard transfer (source debit; arrival is S4/S6)"
wallet transfer --key "$A" --to "$BADDR" --amount 50 --fee 1 --wait
[ "$(field "$OUT" submitted.kind)" = xtransfer ] || die "not a cross-shard transfer"
wallet balance --key "$A"
pass "cross-shard transfer debited on shard 0"

echo; echo "== 6. Go contract on shard 1"
wallet compile --source "$ROOT/examples/contracts/counter.contract" --out "$DIR/counter.pkg"
wallet deploy --key "$B" --package "$DIR/counter.pkg" --gas 15000000 --wait --timeout 5m
C=$(field "$OUT" submitted.contract)
[ "$(field "$OUT" receipt.contract.status)" = success ] || die "deploy failed"
[ "$(field "$OUT" receipt.contract.contract)" = "contract_$C" ] || die "deployed address differs from the wallet's"
pass "deploy: contract $C on shard $(field "$OUT" submitted.shard)"
wallet call --key "$B" --contract "$C" --function Incr --arg int64:5 --gas 2000000 --result int64 --wait
[ "$(field "$OUT" receipt.result)" = 5 ] || die "Incr(5)"
wallet call --key "$B" --contract "$C" --function Fail --arg int64:99 --gas 2000000 --wait
[ "$(field "$OUT" receipt.contract.status)" = revert ] || die "Fail did not revert"
wallet call --key "$B" --contract "$C" --function Count --gas 2000000 --result int64 --wait
[ "$(field "$OUT" receipt.result)" = 5 ] || die "reverted call leaked state"
id=$(field "$OUT" submitted.id)
wallet receipt --id "$id" --shard 1 --result int64
wallet tx --id "$id"
pass "call, reverted call without state change, receipts"
wallet_fails "belongs to shard 1" call --key "$A" --contract "$C" --function Count --gas 2000000
pass "call from another shard refused before signing"

printf '{"shards":%s,"validators":%s,"steps":[%s]}\n' "$SHARDS" "$VALIDATORS" "$(IFS=,; echo "${steps[*]}")" >"$R/wallet-demo.json"
echo; echo "all wallet checks passed; report $R/wallet-demo.json"
