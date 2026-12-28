#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
D=$PWD/data/gck-local
export SHARDNET_DIR=$D/net SHARDNET_BIN=$PWD/runbin GOMAXPROCS=2
mkdir -p "$D"
if [[ ${1:-} == init ]]; then
  [[ ! -e $D/password ]] || exit 1
  go build -o "$SHARDNET_BIN/" ./cmd/gochainkit{,-shard,-wallet}
  openssl rand -hex 24 > "$D/password"
fi
[[ -s $D/password ]] || { echo "Run init first" >&2; exit 1; }
GOCHAINKIT_KEYSTORE_PASSWORD=$(cat "$D/password")
export GOCHAINKIT_KEYSTORE_PASSWORD
net() { scripts/shardnet.sh "$@"; }
gw=$D/gateway.pid
alive() {
  local pid
  [[ -s $gw ]] || return 1
  pid=$(cat "$gw")
  [[ $pid =~ ^[1-9][0-9]*$ ]] && [[ $(ps -p "$pid" -o args=) == *"gochainkit-shard gateway --network $D/net/network.json --listen 127.0.0.1:31900"* ]]
}
ready() {
  for _ in {1..90}; do
    curl -fs --max-time 2 "$1" >/dev/null && return
    sleep 1
  done
  echo "Timeout $1" >&2
  return 1
}
start() {
  net start
  ready http://127.0.0.1:31600/v1/shards/topology
  if ! alive; then
    nohup runbin/gochainkit-shard gateway --network "$D/net/network.json" --listen 127.0.0.1:31900 >>"$D/gateway.log" 2>&1 </dev/null &
    echo $! > "$gw"
  fi
  ready http://127.0.0.1:31900/v1/shards
}
stop() {
  for file in "$gw" "$D"/net/nodes/*/node.pid; do
    [[ -f $file ]] || continue
    pid=$(cat "$file")
    [[ $pid =~ ^[1-9][0-9]*$ ]] || exit 1
    if kill -0 "$pid" 2>/dev/null; then
      expected="--config ${file%/*}/node.yaml"
      if [[ $file == "$gw" ]]; then expected="gateway --network $D/net/network.json"; fi
      [[ $(ps -p "$pid" -o command=) == *"$expected"* ]] || { echo "Unexpected PID $pid" >&2; exit 1; }
    fi
  done
  if alive; then kill "$(cat "$gw")"; fi
  net stop
}
wallet() {
  runbin/gochainkit-wallet account "$@" --api http://127.0.0.1:31900 --keystore "$D/net/faucet/keys"
}
case ${1:-} in
wallet) shift; wallet "$@" ;;
init) net init --profile account-batchbft --shards 1 --validators 21 --election default:21:1:1 --absence-ppm 0 --accounts 2 --balance 1000000000coin --api-port 31600 --p2p-port 31700 --expand-port 0 --genesis-delay 15s
  python3 -c 'import json,sys
for n in json.load(open(sys.argv[1]))["shards"][0]["nodes"][:2]:
    print(n["p2p"]+"/p2p/"+n["peerId"])' "$D/net/network.json" > "$D/seeds" ;;
start) start ;;
stop) stop ;;
restart) stop; start ;;
status) net status; alive && echo "Gateway 127.0.0.1:31900" ;;
*) echo 'init|start|stop|restart|status|wallet'; exit 2 ;;
esac
