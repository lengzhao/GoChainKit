#!/usr/bin/env bash
# Real multi-process neighbor outage drill (S5): 2 shards x VALIDATORS members,
# default K=30 (D=60 s, S=2 s). Each node reads its neighbor's API through a
# local proxy on port+10000; one proxy per direction:
#   CUT=both  cut both directions; CUT=0  shard 1 cannot read shard 0 (B reads A);
#   CUT=1     shard 0 cannot read shard 1.
# The cut starts WARM s after genesis and lasts OUTAGE s; AFTER s are observed.
# TX_RATE transfers/s per shard keep state roots moving.
# Output in OUT: heads.log (member:height:finalized:stateRoot every 2 s),
# events.log, roots.log (state roots of every member at common heights).
# Usage: drill.sh <repo> <out>
set -euo pipefail
REPO=$1; OUT=$2
WARM=${WARM:-120}; OUTAGE=${OUTAGE:-160}; AFTER=${AFTER:-240}; CUT=${CUT:-0}; VALIDATORS=${VALIDATORS:-7}; TX_RATE=${TX_RATE:-2}
EXPERIMENT=${EXPERIMENT:-}   # "" = rules of the checked-out code; s5x = signer finality experiment
OFFLINE=${OFFLINE:-}         # members stopped for the whole run, e.g. "s1-v01 s1-v03"
TOOLS=$(cd "$(dirname "$0")" && pwd)
# Version pinning: the scripts, node binaries, probe and inspect of a run
# all come from one clean commit of REPO; the scripts must be REPO's own.
REPO=$(cd "$REPO" && pwd)
[ "$TOOLS" = "$REPO/scripts/s5x" ] || { echo "drill.sh must run from REPO/scripts/s5x ($TOOLS vs $REPO)" >&2; exit 2; }
[ -z "$(git -C "$REPO" status --porcelain)" ] || { echo "REPO has uncommitted changes; pin a clean commit (series.sh)" >&2; exit 2; }
COMMIT=$(git -C "$REPO" rev-parse HEAD)
export SHARDNET_DIR=$OUT/net SHARDNET_BIN=$OUT/bin GOCHAINKIT_KEYSTORE_PASSWORD=development-only-change-me
# Isolation: each run has its own keys, data directories and closed seed
# list (fresh init under OUT); refuse to start next to any other node.
if pgrep -f "^[^ ]*/bin/gochainkit --config" >/dev/null; then echo "another gochainkit node is running; stop it first" >&2; exit 1; fi
rm -rf "$OUT/net" "$OUT"/*.log; mkdir -p "$OUT"
# Fresh binaries from COMMIT every run, stamped with it.
rm -rf "$OUT/bin"; mkdir -p "$OUT/bin"
(cd "$REPO" && go build -ldflags "-X main.buildCommit=$COMMIT" -o "$OUT/bin/" ./cmd/gochainkit ./cmd/gochainkit-shard ./cmd/gochainkit-storage)
{ echo "commit $COMMIT"; go version; (cd "$OUT/bin" && shasum -a 256 gochainkit gochainkit-shard gochainkit-storage)
  (cd "$TOOLS" && shasum -a 256 *.sh *.py); } > "$OUT/version.log"
(cd "$REPO" && scripts/shardnet.sh init --shards 2 --validators "$VALIDATORS" --genesis-delay 60s --p2p-port 29600 --api-port 28600 --accounts 4 ${EXPERIMENT:+--experiment "$EXPERIMENT"}) >"$OUT/init.log"
for f in "$OUT"/net/nodes/*/node.yaml; do sed -i '' 's#http://127.0.0.1:28\([67]\)#http://127.0.0.1:38\1#' "$f"; done
ports() { for i in $(seq 0 $((VALIDATORS - 1))); do printf '%d ' $((28600 + 100 * $1 + i)); done; }
rm -f "$OUT"/down-*
python3 "$TOOLS/proxy.py" "$OUT/down-0" $(ports 0) >"$OUT/proxy0.log" 2>&1 & P0=$!
python3 "$TOOLS/proxy.py" "$OUT/down-1" $(ports 1) >"$OUT/proxy1.log" 2>&1 & P1=$!
(cd "$REPO" && scripts/shardnet.sh start) >"$OUT/start.log"
if [ -n "$OFFLINE" ]; then (cd "$REPO" && scripts/shardnet.sh stop $OFFLINE) >>"$OUT/start.log"; fi
genesis=$(grep -m1 genesisTime "$OUT/net/platform.yaml" | awk '{print $2}')
python3 "$TOOLS/watch.py" "$OUT/net/network.json" "$OUT/heads.log" & W=$!
# Record the mode every node actually loaded: voter options from its graph
# and whether its support-finality tracker answers.
( sleep $(( genesis + 10 - $(date +%s) )); python3 "$TOOLS/mode.py" "$OUT/net/network.json" start > "$OUT/mode.log" ) &
# Transfers on both shards so state roots move (probe from the funded
# accounts), started once the APIs serve the chain after genesis.
( sleep $(( genesis + 20 - $(date +%s) ))
  for s in 0 1; do "$OUT/bin/gochainkit-shard" probe --network "$OUT/net/network.json" --shard $s --duration $(( WARM + OUTAGE + AFTER - 60 ))s --tx-rate "$TX_RATE" --max-miss-rate 1 --report "$OUT/probe-s$s.json" >"$OUT/probe-s$s.log" 2>&1 & done; wait ) &
cleanup() {
	set +e
	kill $P0 $P1 $W 2>/dev/null
	pkill -f "gochainkit-shard probe --network $OUT" 2>/dev/null
	(cd "$REPO" && scripts/shardnet.sh stop) >/dev/null 2>&1
	pkill -f "$OUT/bin/gochainkit --config" 2>/dev/null
	return 0
}
trap cleanup EXIT
slot() { echo $(( ( $(date +%s) - genesis ) / 2 )); }
sleep $(( genesis + WARM - $(date +%s) ))
case $CUT in both) cut="0 1" ;; *) cut=$CUT ;; esac
echo "$(date +%T) cut reads of shard(s) $cut start (slot $(slot))" | tee -a "$OUT/events.log"
for s in $cut; do touch "$OUT/down-$s"; done
sleep "$OUTAGE"
rm -f "$OUT"/down-*
echo "$(date +%T) cut end (slot $(slot))" | tee -a "$OUT/events.log"
sleep "$AFTER"
echo "$(date +%T) done (slot $(slot))" | tee -a "$OUT/events.log"
python3 "$TOOLS/mode.py" "$OUT/net/network.json" end >> "$OUT/mode.log" || true
python3 "$TOOLS/blocks.py" "$OUT/net/network.json" > "$OUT/blocks.log" 2>&1 || true
# Restart checks against the probe record (final block before the restart,
# final success transfers): first offline on the stopped members' disks
# (gochainkit-storage inspect re-derives every block, no network), then
# online after they rejoin and catch up.
echo "$(date +%T) stop s0-v01 s1-v01 for the offline check" | tee -a "$OUT/events.log"
(cd "$REPO" && scripts/shardnet.sh stop s0-v01 s1-v01) >>"$OUT/start.log" 2>&1
: > "$OUT/offline.log"; offline_ok=1
for m in s0-v01 s1-v01; do
	s=${m:1:1}
	if "$OUT/bin/gochainkit-storage" inspect --config "$OUT/net/nodes/$m/node.yaml" --record "$OUT/probe-s$s.json.txs.json" >>"$OUT/offline.log" 2>&1; then
		echo "$m offline OK" >>"$OUT/offline.log"
	else
		echo "$m offline FAILED" >>"$OUT/offline.log"; offline_ok=0
	fi
done
[ $offline_ok = 1 ] && echo "OFFLINE OK" >>"$OUT/offline.log" || echo "OFFLINE FAILED" >>"$OUT/offline.log"
cat "$OUT/offline.log"
echo "$(date +%T) restart s0-v01 s1-v01 for the online check" | tee -a "$OUT/events.log"
(cd "$REPO" && scripts/shardnet.sh start s0-v01 s1-v01) >>"$OUT/start.log" 2>&1
python3 "$TOOLS/recheck.py" --commit "$COMMIT" "$OUT/net/network.json" "$OUT" s0-v01 s1-v01 > "$OUT/recheck.log" 2>&1 || true
cat "$OUT/recheck.log"
# Load verdict: a run whose probes submitted or included (in a block) no
# transfer, or whose shard produced no block, is a failed run.
python3 - "$OUT" > "$OUT/verdict.log" <<'PY' || true
import json, sys, os
bad = []
for s in (0, 1):
    p = os.path.join(sys.argv[1], f"probe-s{s}.json")
    try:
        t = json.load(open(p)).get("transfers") or {}
    except Exception as e:
        bad.append(f"shard {s}: no probe report ({e})"); continue
    rep = json.load(open(p))
    h = rep.get("heights") or [0, 0]
    produced = (rep.get("slots") or {}).get("produced", 0)
    print(f"shard {s}: probe heights {h[0]}..{h[1]}, blocks produced {produced}")
    if produced == 0:
        bad.append(f"shard {s}: no blocks produced during the probe")
    sub, inc = t.get("submitted", 0), t.get("included", 0)
    print(f"shard {s}: transfers submitted {sub}, rejected {t.get('rejected', 0)}, in a block (blockId) {inc}; "
          f"final chain of {t.get('finalNode')} up to {t.get('finalHeight', 0)}: included {t.get('finalChain', 0)}, success receipts {t.get('receipts', 0)}, "
          f"occurrences {t.get('occurrences', 0)}, duplicated {t.get('duplicates', 0)}; errors {t.get('errors', [])[:3]}")
    if t.get("duplicates", 0):
        bad.append(f"shard {s}: {t['duplicates']} transfers on the final chain twice")
    if t.get("receipts", 0) != t.get("finalChain", 0) or t.get("occurrences", 0) != t.get("finalChain", 0):
        bad.append(f"shard {s}: final-chain transfers {t.get('finalChain', 0)} vs receipts {t.get('receipts', 0)} / occurrences {t.get('occurrences', 0)}")
    if sub == 0 or inc == 0:
        bad.append(f"shard {s}: zero transfers (submitted {sub}, included {inc})")
print("FAILED: " + "; ".join(bad) if bad else "LOAD OK")
PY
cat "$OUT/verdict.log"
# Finality agreement: every member's finalized block at common heights.
python3 "$TOOLS/agree.py" "$OUT/net/network.json" > "$OUT/agree.log" || true
# State roots at common heights on every member (block by height).
python3 - "$OUT/net/network.json" > "$OUT/roots.log" <<'PY' || echo "roots.log incomplete" >&2
import json, sys, base64, urllib.request
net = json.load(open(sys.argv[1]))
for s, sh in enumerate(net["shards"]):
    heads = []
    for n in sh["nodes"]:
        try:
            r = json.load(urllib.request.urlopen(n["api"] + "/v1/chain/head", timeout=2))
        except Exception:
            continue  # offline member
        heads.append(json.loads(base64.b64decode(r["data"]))["Header"]["Height"])
    top = min(heads) - 2
    for h in sorted({60, 89, 100, 119, 130, 160, top}):
        if h > top: continue
        roots = set()
        for n in sh["nodes"]:
            try:
                c = json.load(urllib.request.urlopen(f"{n['api']}/v1/shards/{s}/heights/{h}", timeout=2))
                bid = c["ids"][0]
                r = json.load(urllib.request.urlopen(f"{n['api']}/v1/blocks/{bid}", timeout=2))
                hdr = json.loads(base64.b64decode(r["data"]))["Header"]
                roots.add(base64.b64decode(hdr["StateRoot"]).hex()[:16] + "/" + bid[:12])
            except Exception as e:
                roots.add(f"err:{e}")
        print(f"shard {s} height {h}: {len(sh['nodes'])} members -> {len(roots)} distinct (root/id) {sorted(roots)}")
PY
grep -q "^LOAD OK" "$OUT/verdict.log"
grep -q "^RECHECK OK" "$OUT/recheck.log"
grep -q "^OFFLINE OK" "$OUT/offline.log"
