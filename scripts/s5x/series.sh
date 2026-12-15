#!/usr/bin/env bash
# Pinned comparison series: every run of the series uses one commit for the
# scripts, node binaries, probe and inspect. A detached worktree of COMMIT
# is created (or reused if it is exactly COMMIT and clean) and drill.sh and
# chaos.sh run from it, so editing the working repository cannot leak into a
# running series. Runs are sequential, each fresh, same chaos as s5x6.
# Usage: series.sh <commit> <results dir> name:experiment ...
#   e.g. series.sh 1a2b3c ~/s5-drill/results-s5x s5x33:s5x-bs2p-ph
set -euo pipefail
SRC=$(cd "$(dirname "$0")/../.." && pwd)
COMMIT=$(git -C "$SRC" rev-parse --verify "$1^{commit}"); R=$2; shift 2
[ $# -gt 0 ] || { echo "no runs" >&2; exit 2; }
W=/tmp/s5x-pin-${COMMIT:0:12}
if [ ! -d "$W" ]; then git -C "$SRC" worktree add --detach "$W" "$COMMIT" >/dev/null; fi
[ "$(git -C "$W" rev-parse HEAD)" = "$COMMIT" ] && [ -z "$(git -C "$W" status --porcelain)" ] || { echo "$W is not a clean checkout of $COMMIT" >&2; exit 2; }
mkdir -p "$R"
for spec in "$@"; do
	name=${spec%%:*}; exp=${spec#*:}; OUT=$R/$name; rm -rf "$OUT"; mkdir -p "$OUT"
	echo "$(date +%T) start $name experiment='$exp' commit $COMMIT" >> "$R/series.log"
	(EXPERIMENT=$exp CUT=0 OFFLINE="s0-v02 s1-v02" "$W/scripts/s5x/drill.sh" "$W" "$OUT" > "$OUT/drill.out" 2>&1; echo "drill exit $?" >> "$OUT/drill.out") &
	sleep 5
	(RESTART_AT=200 "$W/scripts/s5x/chaos.sh" "$W" "$OUT" > "$OUT/chaos.out" 2>&1) &
	wait
	echo "$(date +%T) end $name: $(tail -1 "$OUT/drill.out")" >> "$R/series.log"
	sleep 5
done
echo "$(date +%T) series done" >> "$R/series.log"
