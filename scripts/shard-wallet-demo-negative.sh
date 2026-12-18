#!/usr/bin/env bash
# Offline negative checks of scripts/shard-wallet-demo.sh: extracts the real
# transfer_view and track functions and feeds them mocked gateway answers
# from the reviewed counterexamples. Every case must be rejected. No network.
#   bash scripts/shard-wallet-demo-negative.sh
set -u
cd "$(dirname "$0")/.."
fail=0
run() { # name expected(0|1) body
	local name=$1 want=$2 body=$3 got
	( ROOT=$PWD; R=$(mktemp -d); GATEWAY=mock; PP=pp
	  die() { echo "  die: $*" >&2; exit 1; }
	  show() { cat >/dev/null; }
	  eval "$(awk '/^transfer_view\(\) \{/,/^\}/' scripts/shard-wallet-demo.sh)"
	  eval "$(awk '/^track\(\) \{/,/^\}/' scripts/shard-wallet-demo.sh)"
	  XSRC=1 XID=$(printf 'a%.0s' $(seq 64)) XDST=2 XAMT=50
	  eval "$body" ) >/dev/null 2>&1
	got=$?; [ "$got" -ne 0 ] && got=1
	if [ "$got" = "$want" ]; then echo "ok   $name"; else echo "FAIL $name (exit $got, want $want)"; fail=1; fi
}
A=$(printf 'a%.0s' $(seq 64)); B=$(printf 'b%.0s' $(seq 64))
hops='[{"shard":1,"slot":"10","verified":true,"found":true,"height":"10","block":"s"},{"shard":2,"slot":"12","verified":true,"found":true,"height":"12","block":"d"}]'
good="{\"origin\":1,\"tx\":\"$A\",\"dst\":2,\"amount\":\"50\",\"status\":\"credited\",\"hops\":$hops}"
run "transfer: genuine credited answer" 0 "curl() { echo '$good'; }; transfer_view"
run "transfer: other transaction, conflicting destination hop" 1 "curl() { echo '${good/$A/$B}' | python3 -c 'import json,sys; v=json.load(sys.stdin); v[\"hops\"][1][\"conflict\"]=\"wrong\"; print(json.dumps(v))'; }; transfer_view"
run "transfer: unverified destination hop" 1 "curl() { echo '${good}' | sed 's/\"verified\":true,\"found\":true,\"height\":\"12\"/\"verified\":false,\"found\":true,\"height\":\"12\"/'; }; transfer_view"
run "transfer: wrong amount" 1 "curl() { echo '${good/\"50\"/\"49\"}'; }; transfer_view"
msg() { echo "{\"origin\":1,\"tx\":\"$1\",\"seq\":0,\"dst\":2,\"contract\":\"contract_pp\",\"status\":\"$2\",\"result\":{\"status\":\"$3\"},\"hops\":$hops}"; }
run "message: genuine failed Pong" 0 "curl() { echo '$(msg EXPECTED failed failed)'; }; track EXPECTED 0 failed"
run "message: failed Pong counterexample (other tx/seq/dst, result success, no hops)" 1 "curl() { echo '{\"origin\":1,\"tx\":\"OTHER\",\"seq\":3,\"dst\":9,\"status\":\"failed\",\"result\":{\"status\":\"success\"},\"hops\":[]}'; }; track EXPECTED 0 failed"
run "message: failed status with successful result" 1 "curl() { echo '$(msg EXPECTED failed success)'; }; track EXPECTED 0 failed"
run "message: success for another transaction" 1 "curl() { echo '$(msg OTHER success success)'; }; track EXPECTED 0 success"
exit $fail
