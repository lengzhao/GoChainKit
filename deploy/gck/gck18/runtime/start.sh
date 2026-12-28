#!/bin/bash
set -euo pipefail
export GCK_SCRIPT=/native/scripts/gck-local.sh
if [[ ! -f data/gck-local/net/network.json ]]; then
  bash "$GCK_SCRIPT" init
fi
trap 'bash "$GCK_SCRIPT" stop; exit' TERM INT
bash "$GCK_SCRIPT" start
socat TCP-LISTEN:28725,reuseaddr,fork TCP:127.0.0.1:18725 &
socat TCP-LISTEN:31901,reuseaddr,fork TCP:127.0.0.1:31900 &
runbin/web &
wait $!
