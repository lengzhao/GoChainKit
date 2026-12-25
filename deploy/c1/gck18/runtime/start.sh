#!/bin/bash
set -euo pipefail
export C1_SCRIPT=/native/scripts/c1-local.sh
if [[ ! -f data/c1-local/net/network.json ]]; then
  bash "$C1_SCRIPT" init
fi
trap 'bash "$C1_SCRIPT" stop; exit' TERM INT
bash "$C1_SCRIPT" start
socat TCP-LISTEN:28725,reuseaddr,fork TCP:127.0.0.1:18725 &
socat TCP-LISTEN:31901,reuseaddr,fork TCP:127.0.0.1:31900 &
runbin/web &
wait $!
