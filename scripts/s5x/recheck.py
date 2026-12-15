"""Online catch-up recheck after a restart, against the probe record taken
before it (probe-s<N>.json.txs.json: finalHeight, finalBlockId, finalSuccess,
included). Every expected member must exist and answer; for each:
  - final height not below the recorded one;
  - its block at the recorded final height == the recorded final block ID;
  - every recorded final success transfer in the recorded block with the
    recorded receipt bytes.
Transfers that were only included (possibly above finality, the unfinalized
suffix) are reported separately and do not decide the result.
The record's format and commit must equal the run's (--commit): a record
from another version is a hard error, never a pass or a silent miss.
Usage: recheck.py --commit C <network.json> <out dir> member..."""
import base64, json, sys, time, urllib.request
FORMAT = "s5x-record/2"
if len(sys.argv) < 5 or sys.argv[1] != "--commit":
    sys.exit("usage: recheck.py --commit C <network.json> <out dir> member...")
commit = sys.argv[2]
net = json.load(open(sys.argv[3])); out = sys.argv[4]; expected = sys.argv[5:]
if not expected:
    sys.exit("recheck: no members to check")
def get(url):
    return json.load(urllib.request.urlopen(url, timeout=3))
def final(api):
    try:
        return get(api + "/v1/finality/support")["height"]
    except Exception:
        h = json.loads(base64.b64decode(get(api + "/v1/chain/head")["data"]))["Header"]
        f = h.get("Finality")
        return json.loads(base64.b64decode(f))["Finalized"]["Height"] if f else 0
nodes = {n["member"]: (s, n) for s, sh in enumerate(net["shards"]) for n in sh["nodes"]}
bad = 0
for member in expected:
    if member not in nodes:
        print(f"{member}: not in the network -> FAILED"); bad += 1; continue
    s, node = nodes[member]
    try:
        rec = json.load(open(f"{out}/probe-s{s}.json.txs.json"))
    except Exception as e:
        print(f"{member}: no probe record ({e}) -> FAILED"); bad += 1; continue
    if rec.get("format") != FORMAT or rec.get("commit") != commit:
        print(f"{member}: record version mismatch (format {rec.get('format')!r} commit {rec.get('commit')!r}; "
              f"recheck expects {FORMAT!r} commit {commit!r}) -> FAILED")
        bad += 1; continue
    want, want_id = rec.get("finalHeight", 0), rec.get("finalBlockId", "")
    succ, inc = rec.get("finalSuccess") or {}, rec.get("included") or {}
    f, deadline = -1, time.time() + 90
    while time.time() < deadline:
        try:
            f = final(node["api"])
            if f >= want:
                break
        except Exception:
            pass
        time.sleep(2)
    try:
        got_id = get(f"{node['api']}/v1/shards/{s}/heights/{want}")["ids"][0]
    except Exception as e:
        got_id = f"err {e}"
    same = receipts = 0
    for tid, w in succ.items():
        try:
            if get(f"{node['api']}/v1/transactions/{tid}").get("blockId") != w["blockId"]:
                continue
            same += 1
            r = get(f"{node['api']}/v1/receipts/{tid}")
            if r.get("blockId") == w["blockId"] and base64.b64decode(r["data"]) == base64.b64decode(w["receipt"]):
                receipts += 1
        except Exception:
            pass
    suffix = sum(1 for t in inc if t not in succ)
    suffix_same = 0
    for tid, bid in inc.items():
        if tid in succ:
            continue
        try:
            if get(f"{node['api']}/v1/transactions/{tid}").get("blockId") == bid:
                suffix_same += 1
        except Exception:
            pass
    ok = want_id != "" and f >= want and got_id == want_id and same == len(succ) and receipts == len(succ)
    bad += 0 if ok else 1
    print(f"{member} online after restart: final {f} (recorded {want}); block at {want} == recorded {want_id[:16]}: {got_id == want_id}; "
          f"final success transfers same block {same}/{len(succ)}, same receipt {receipts}/{len(succ)} -> {'OK' if ok else 'FAILED'} | "
          f"not final at record time (unfinalized suffix, informational): {suffix_same}/{suffix} still in the same block")
print("RECHECK OK" if bad == 0 else "RECHECK FAILED")
sys.exit(1 if bad else 0)
