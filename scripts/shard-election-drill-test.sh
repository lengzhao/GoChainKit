#!/usr/bin/env bash
# Capture the real init arguments without compiling or starting a network.
set -euo pipefail
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
cat >"$work/bin/go" <<'BUILD'
#!/usr/bin/env bash
set -eu
cat >"$SHARDNET_BIN/gochainkit-shard" <<'INIT'
#!/usr/bin/env bash
set -eu
while [ "$#" -gt 0 ]; do
    if [ "$1" = --election ]; then echo "$2" >"$DRILL_DIR/args"; exit 42; fi
    shift
done
exit 1
INIT
chmod +x "$SHARDNET_BIN/gochainkit-shard"
BUILD
chmod +x "$work/bin/go"
export PATH="$work/bin:$PATH" TERM=xterm-256color
check_term() {
    export DRILL_DIR="$work/$1"
    bash "$(dirname "$0")/shard-election-drill.sh" >/dev/null && exit 1
    grep -Fx "$1:4:10coin:10coin:1coin" "$DRILL_DIR/args"
}
unset TERM_SLOTS
check_term 90
export TERM_SLOTS=120
check_term 120
