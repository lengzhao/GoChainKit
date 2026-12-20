#!/usr/bin/env bash
# One-host sharded PoA network: N shards × 21 members, one process per member.
#
#   scripts/shardnet.sh build                 build gochainkit, gochainkit-shard and gochainkit-shard-test into $SHARDNET_BIN
#   scripts/shardnet.sh init [init flags]     generate keys, platform.yaml, node configs (gochainkit-shard init)
#   scripts/shardnet.sh start [member...]     start all (or the named) members in the background
#   scripts/shardnet.sh stop [member...]      SIGTERM, wait for clean shutdown
#   scripts/shardnet.sh kill [member...]      SIGKILL (crash drill)
#   scripts/shardnet.sh restart member...     stop then start
#   scripts/shardnet.sh status                pid, height and head of every member
#   scripts/shardnet.sh probe [probe flags]   gochainkit-shard-test probe against this network
#
# Environment: SHARDNET_DIR (default data/shardnet), SHARDNET_PPROF_BASE
# (optional pprof port base), SHARDNET_BIN (default
# $SHARDNET_DIR/../shardnet-bin), GOCHAINKIT_KEYSTORE_PASSWORD (required for
# init/start/probe with --tx-rate; development default below).
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
export PYTHONPATH="$ROOT/scripts${PYTHONPATH:+:$PYTHONPATH}"
DIR=${SHARDNET_DIR:-$ROOT/data/shardnet}
BIN=${SHARDNET_BIN:-$(dirname "$DIR")/shardnet-bin}
export GOCHAINKIT_KEYSTORE_PASSWORD=${GOCHAINKIT_KEYSTORE_PASSWORD:-development-only-change-me}

die() { echo "shardnet: $*" >&2; exit 1; }

members() {
	[ -f "$DIR/network.json" ] || die "no network at $DIR (run init)"
	python3 -c 'import json,sys
for s in json.load(open(sys.argv[1]))["shards"]:
    for n in s["nodes"]: print(n["member"], n["directory"], n["config"], n["api"])' "$DIR/network.json"
}

selected() { # member dir config api, filtered by arguments
	if [ $# -eq 0 ]; then members; return; fi
	local want=" $* "
	members | while read -r m d c a; do
		case "$want" in *" $m "*) echo "$m $d $c $a" ;; esac
	done
}

pid_of() { [ -f "$1/node.pid" ] && kill -0 "$(cat "$1/node.pid")" 2>/dev/null && cat "$1/node.pid"; }

cmd_build() {
	mkdir -p "$BIN"
	(cd "$ROOT" && go build -o "$BIN/" ./cmd/gochainkit ./cmd/gochainkit-shard ./cmd/gochainkit-shard-test)
	echo "binaries in $BIN"
}

cmd_init() {
	[ -x "$BIN/gochainkit-shard" ] || cmd_build
	"$BIN/gochainkit-shard" init --out "$DIR" "$@"
}

cmd_start() {
	[ -x "$BIN/gochainkit" ] || cmd_build
	local n=0
	while read -r m d c a; do
		if pid=$(pid_of "$d"); then echo "$m already running ($pid)"; continue; fi
		local pprof=
		# SHARDNET_PPROF_BASE=<port>: member k of shard s serves pprof on base+100·s+k.
		if [ -n "${SHARDNET_PPROF_BASE:-}" ]; then
			local s=${m#s}; s=${s%%-*}; local k=${m##*-v}
			pprof=127.0.0.1:$((SHARDNET_PPROF_BASE + 100 * 10#$s + 10#$k))
		fi
		GOCHAINKIT_PPROF=$pprof nohup "$BIN/gochainkit" --config "$c" >>"$d/node.log" 2>&1 &
		echo $! >"$d/node.pid"
		n=$((n + 1))
	done < <(selected "$@")
	echo "started $n member(s)"
}

signal_and_wait() { # signal members...
	local sig=$1; shift
	local pids=()
	while read -r m d c a; do
		if pid=$(pid_of "$d"); then kill "-$sig" "$pid"; pids+=("$pid:$d:$m"); fi
	done < <(selected "$@")
	for entry in "${pids[@]+"${pids[@]}"}"; do
		IFS=: read -r pid d m <<<"$entry"
		for _ in $(seq 100); do kill -0 "$pid" 2>/dev/null || break; sleep 0.1; done
		kill -0 "$pid" 2>/dev/null && { echo "$m did not exit, killing"; kill -KILL "$pid"; }
		rm -f "$d/node.pid"
		echo "$m stopped ($sig)"
	done
}

cmd_status() {
	printf '%-8s %-7s %-7s %s\n' MEMBER PID HEIGHT HEAD
	while read -r m d c a; do
		local pid height head
		pid=$(pid_of "$d" || echo -)
		read -r height head < <(curl -fsS --max-time 1 "$a/v1/chain/head" 2>/dev/null | python3 -c 'import json,sys,base64,shard_wire
r=json.load(sys.stdin); h=shard_wire.view(base64.b64decode(r["data"]))["Header"]; print(h["Height"], r["id"][:16])' 2>/dev/null || echo "- -")
		printf '%-8s %-7s %-7s %s\n' "$m" "$pid" "$height" "$head"
	done < <(members)
}

cmd=${1:-}
[ $# -gt 0 ] && shift
case "$cmd" in
build) cmd_build ;;
init) cmd_init "$@" ;;
start) cmd_start "$@" ;;
stop) signal_and_wait TERM "$@" ;;
kill) [ $# -gt 0 ] || die "kill needs member names"; signal_and_wait KILL "$@" ;;
restart) [ $# -gt 0 ] || die "restart needs member names"; signal_and_wait TERM "$@"; cmd_start "$@" ;;
status) cmd_status ;;
probe) "$BIN/gochainkit-shard-test" probe --network "$DIR/network.json" "$@" ;;
*) sed -n '2,15p' "$0"; exit 2 ;;
esac
