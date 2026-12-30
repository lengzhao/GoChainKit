#!/usr/bin/env bash
# Connects to an already-running local network using its generated wallet.json.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
: "${CONFIG:?set CONFIG to wallet.json}"
DIR=${DIR:-$(mktemp -d "${TMPDIR:-/tmp}/walletkit-browser.XXXXXX")}
mkdir -p "$DIR"
CHROME=${CHROME:-"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
PORT=${PORT:-8890}; DEVTOOLS=${DEVTOOLS:-9443}
cleanup(){ kill ${wallet:-} ${chrome:-} 2>/dev/null || true; }
trap cleanup EXIT
(cd "$ROOT/examples/passkey" && go build -o "$DIR/wallet" .)
"$DIR/wallet" -config "$CONFIG" -addr "localhost:$PORT" -origin "http://localhost:$PORT" >"$DIR/wallet.log" 2>&1 &
wallet=$!
"$CHROME" --headless=new --remote-debugging-port="$DEVTOOLS" --user-data-dir="$DIR/profile" --no-first-run about:blank >"$DIR/chrome.log" 2>&1 &
chrome=$!
"$CHROME" --version >"$DIR/chrome-version.txt"
ready=0
for _ in $(seq 80); do
 if curl -fsS "http://localhost:$PORT/api/state" >/dev/null 2>&1; then ready=1;break;fi
 if ! kill -0 "$wallet" 2>/dev/null;then cat "$DIR/wallet.log" >&2;exit 1;fi
 sleep 0.2
done
[ "$ready" = 1 ] || { cat "$DIR/wallet.log" >&2;exit 1; }
node "$ROOT/scripts/localhost-wallet-chrome.mjs" "$DEVTOOLS" "http://localhost:$PORT/" | tee "$DIR/browser-evidence.jsonl"
