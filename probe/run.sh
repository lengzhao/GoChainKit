set -eu
mode=--headless=new
if test -n "${VISIBLE:-}"; then mode=--force-renderer-accessibility; fi
profile=$(mktemp -d "$PWD/probe/profile.XXXXXX")
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" $mode --no-first-run --no-default-browser-check --user-data-dir="$profile" --remote-debugging-port=0 about:blank >"$profile/chrome.log" 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null || true' EXIT
for i in {1..100}; do test -s "$profile/DevToolsActivePort" && break; sleep .1; done
CHROME_PID=$pid node probe/live.mjs "$(head -1 "$profile/DevToolsActivePort")"
