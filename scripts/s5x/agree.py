# For each shard: the lowest finalized height over its members, then every
# member's block ID at that height and at a few heights below it. One ID per
# height means the members agree on finality.
import json, sys, base64, urllib.request
net = json.load(open(sys.argv[1]))
def get(u):
    return json.load(urllib.request.urlopen(u, timeout=2))
for s, sh in enumerate(net["shards"]):
    finals = []
    for n in sh["nodes"]:
        try:
            r = get(n["api"] + "/v1/chain/head"); h = json.loads(base64.b64decode(r["data"]))["Header"]
            fin = h.get("Finality"); f = json.loads(base64.b64decode(fin))["Finalized"]["Height"] if fin else 0
            try: f = get(n["api"] + "/v1/finality/support")["height"]
            except Exception: pass
            finals.append(f)
        except Exception:
            pass
    if not finals:
        print(f"shard {s}: no member reachable"); continue
    top = min(finals)
    for h in (top, top - 10, top - 50):
        if h <= 0: continue
        ids = set()
        for n in sh["nodes"]:
            try: ids.add(get(f"{n['api']}/v1/shards/{s}/heights/{h}")["ids"][0][:16])
            except Exception as e: ids.add("unreachable")
        print(f"shard {s} finalized height {h}: members' blocks {sorted(ids)} (finals {sorted(finals)})")
