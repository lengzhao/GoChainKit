#!/usr/bin/env bash
# End-to-end check of wallet/account against a real GoChainKit sharded
# network: builds GoChainKit from this checkout
# (or uses GOCHAINKIT_SRC), starts SHARDS(2) × VALIDATORS(1) local PoA nodes
# and the gateway, then runs TestLiveNetwork:
#   - explicit-shard transfers signed with the encrypted GoChainKit keystore,
#     submitted to the nodes, confirmed, receipts bound to the transaction;
#   - balances and nonces move only on the executing shard (amount + fee);
#   - Shard / Fee / Nonce / Amount changed after signing are rejected (4xx);
#   - a passkey-approved transfer (virtual authenticator), refused for another
#     shard and for a second use;
#   - a cross-shard transfer whose source receipt carries the outbound
#     envelope, followed by destination credit verified by transaction ID.
# Evidence: $DIR/evidence.jsonl and $DIR/test.log.
#
# Environment: DIR (default: mktemp), GOCHAINKIT_SRC, VALIDATORS (1),
# API_PORT (47100), P2P_PORT (47300), GATEWAY_PORT (47999), KEEP=1.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
DIR=${DIR:-$(mktemp -d "${TMPDIR:-/tmp}/walletkit-gck.XXXXXX")}
VALIDATORS=${VALIDATORS:-1}
API_PORT=${API_PORT:-47100}
P2P_PORT=${P2P_PORT:-47300}
GATEWAY="127.0.0.1:${GATEWAY_PORT:-47999}"
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}
export SHARDNET_DIR="$DIR/net" SHARDNET_BIN="$DIR/bin"
mkdir -p "$DIR/bin"

GOCHAINKIT_SRC=${GOCHAINKIT_SRC:-$ROOT}
NET="$GOCHAINKIT_SRC/scripts/shardnet.sh"

cleanup() {
	[ "${KEEP:-0}" = 1 ] && { echo "network left running in $DIR"; return; }
	[ -n "${gw:-}" ] && kill "$gw" 2>/dev/null || true
	"$NET" stop >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "== build"
(cd "$GOCHAINKIT_SRC" && go build -o "$DIR/bin/" ./cmd/gochainkit ./cmd/gochainkit-shard)

echo "== network: 2 shards × $VALIDATORS members (gas prices: shard 1 = 1, shard 2 = 2)"
"$NET" init --shards 2 --validators "$VALIDATORS" --accounts 2 --genesis-delay 6s --delay-seconds 4 \
	--fee 1:1 --fee 2:2 --follow-api-port "${FOLLOW_API_PORT:-50100}" --follow-p2p-port "${FOLLOW_P2P_PORT:-51100}" --p2p-port "$P2P_PORT" --api-port "$API_PORT"
"$NET" start
"$DIR/bin/gochainkit-shard" gateway --network "$DIR/net/network.json" --listen "$GATEWAY" >"$DIR/gateway.log" 2>&1 &
gw=$!
ready=0
for _ in $(seq 200); do
	if body=$(curl -fsS "http://$GATEWAY/v1/shards" 2>/dev/null) && grep -q '"reachable":true' <<<"$body" && ! grep -q '"reachable":false' <<<"$body"; then
		ready=1
		break
	fi
	sleep 0.3
done
[ "$ready" = 1 ] || { echo "gateway not ready: ${body:-}" >&2; exit 1; }

echo "== TestLiveNetwork"
cd "$ROOT/wallet/account"
set +e
WALLETKIT_GCK_GATEWAY="http://$GATEWAY" WALLETKIT_GCK_KEYSTORE="$DIR/net/faucet/keys" WALLETKIT_GCK_KEY=account-000 \
	go test -run TestLiveNetwork -count=1 -v . 2>&1 | tee "$DIR/test.log"
rc=${PIPESTATUS[0]}
set -e
sed -n 's/.*EVIDENCE //p' "$DIR/test.log" >"$DIR/evidence.jsonl"
echo "== evidence: $DIR/evidence.jsonl ($(wc -l <"$DIR/evidence.jsonl") records)"
grep -q -- '--- PASS: TestLiveNetwork' "$DIR/test.log" || rc=1
exit "$rc"
