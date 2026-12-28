#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
D=$PWD/data/gck-local
J=$D/observer/node
mkdir -p "$D/observer"
if [[ ! -f $D/observer/password ]]; then openssl rand -hex 24 >"$D/observer/password"; fi
export GOCHAINKIT_KEYSTORE_PASSWORD="$(cat "$D/observer/password")" GOMAXPROCS=2
if [[ ! -f $J/node.yaml ]]; then
  [[ -d $J/keys ]] || runbin/gochainkit-shard keygen --dir "$J" >/dev/null
  args=()
  while read -r seed; do args+=(--seed "$seed"); done < "$D/seeds"
  [[ ${#args[@]} == 4 ]]
  runbin/gochainkit-shard config --manifest "$D/net/platform.yaml" --dir "$J" --member observer --shard 1 --api 127.0.0.1:31690 --p2p /ip4/127.0.0.1/tcp/31790 "${args[@]}"
fi
exec runbin/gochainkit --config "$J/node.yaml" "$@"
