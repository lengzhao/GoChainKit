#!/usr/bin/env bash
# Simulated SPC drill: builds examples/passkey, serves it on its own port and
# drives headless Chrome (virtual authenticator, SPC auto-accept/reject) with
# scripts/spc-chrome-e2e.mjs. Needs Chrome/Chromium on macOS or Windows-like
# desktop (SPC is unavailable on Linux) and Node >= 22.
#
#	scripts/spc-e2e.sh              # port 8790, DevTools port 9333
#	PORT=8791 DEVTOOLS=9334 CHROME=/path/to/chrome scripts/spc-e2e.sh
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
PORT=${PORT:-8790}
DEVTOOLS=${DEVTOOLS:-9333}
CHROME=${CHROME:-"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
work=$(mktemp -d)
cleanup() {
  kill ${demo:-} ${chrome:-} 2>/dev/null || true
  wait || true
  # Chromium helpers may flush the profile after the parent exits.
  for delay in 1 2 4; do
    sleep "$delay"
    rm -rf "$work" && return 0
  done
  return 1
}
trap cleanup EXIT
(cd "$root/examples/passkey" && go build -o "$work/demo" .)
"$work/demo" -addr "localhost:$PORT" -origin "http://localhost:$PORT" >"$work/demo.log" 2>&1 &
demo=$!
"$CHROME" --headless=new --remote-debugging-port="$DEVTOOLS" --user-data-dir="$work/profile" --no-first-run about:blank >"$work/chrome.log" 2>&1 &
chrome=$!
sleep 2
"$CHROME" --version || true
node "$root/scripts/spc-chrome-e2e.mjs" "$DEVTOOLS" "http://localhost:$PORT/"
