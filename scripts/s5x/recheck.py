"""Restart recheck: after members restart, compare their view with the probe
record taken before. For each shard's restarted member: final height not
below the probe's, the block at the probe's final height equal to a member
that kept running, and every included transfer in the same block with a
success receipt (TransferReceipt = [1]).
Usage: recheck.py <network.json> <out dir> member..."""
import base64, json, sys, time, urllib.request
net = json.load(open(sys.argv[1])); out = sys.argv[2]; restarted = set(sys.argv[3:])
def get(url):
    return json.load(urllib.request.urlopen(url, timeout=3))
def final(api):
    try:
        return get(api + "/v1/finality/support")["height"]
    except Exception:
        h = json.loads(base64.b64decode(get(api + "/v1/chain/head")["data"]))["Header"]
        f = h.get("Finality")
        return json.loads(base64.b64decode(f))["Finalized"]["Height"] if f else 0
def at(api, s, h):
    return get(f"{api}/v1/shards/{s}/heights/{h}")["ids"][0]
bad = 0
for s, sh in enumerate(net["shards"]):
    rep = json.load(open(f"{out}/probe-s{s}.json"))
    t = rep.get("transfers") or {}
    txs = json.load(open(f"{out}/probe-s{s}.json.txs.json"))
    node = next((n for n in sh["nodes"] if n["member"] in restarted), None)
    ref = next((n for n in sh["nodes"] if n["member"] not in restarted and n["member"] == t.get("finalNode")), None) \
        or next((n for n in sh["nodes"] if n["member"] not in restarted), None)
    if node is None:
        continue
    want = t.get("finalHeight", 0)
    deadline = time.time() + 90
    f = -1
    while time.time() < deadline:
        try:
            f = final(node["api"])
            if f >= want:
                break
        except Exception:
            pass
        time.sleep(2)
    same_block = "-"
    try:
        same_block = at(node["api"], s, want) == at(ref["api"], s, want)
    except Exception as e:
        same_block = f"err {e}"
    blocks = receipts = 0
    for tid, bid in txs.items():
        try:
            if get(f"{node['api']}/v1/transactions/{tid}").get("blockId") == bid:
                blocks += 1
            r = get(f"{node['api']}/v1/receipts/{tid}")
            if r.get("blockId") == bid and base64.b64decode(r["data"]) == b"\x01":
                receipts += 1
        except Exception:
            pass
    ok = f >= want and same_block is True and blocks == len(txs) and receipts == len(txs)
    bad += 0 if ok else 1
    print(f"shard {s} {node['member']} after restart: final {f} (probe {want}), block at {want} same as {ref['member']}: {same_block}, "
          f"transfers in the same block {blocks}/{len(txs)}, success receipts {receipts}/{len(txs)} -> {'OK' if ok else 'FAILED'}")
print("RECHECK OK" if bad == 0 else "RECHECK FAILED")
