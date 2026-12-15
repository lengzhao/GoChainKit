"""Count block kinds on each shard's canonical chain (first reachable member):
normal (signed by a producer), placeholder (no producer, no timeout
certificate: S5x deterministic placeholder) and TC fill (timeout
certificate). Also the longest run of consecutive placeholders.
Usage: blocks.py <network.json>"""
import base64, json, sys, urllib.request
net = json.load(open(sys.argv[1]))
def get(url):
    return json.load(urllib.request.urlopen(url, timeout=3))
for s, sh in enumerate(net["shards"]):
    for n in sh["nodes"]:
        try:
            r = get(n["api"] + "/v1/chain/head")
        except Exception:
            continue
        kinds = {"normal": 0, "placeholder": 0, "tc-fill": 0}
        run = longest = 0
        ph_heights = []
        while True:
            h = json.loads(base64.b64decode(r["data"]))["Header"]
            if h["Height"] == 0:
                break
            if h.get("Timeout"):
                kinds["tc-fill"] += 1; run = 0
            elif not h.get("Producer"):
                kinds["placeholder"] += 1; run += 1; ph_heights.append(h["Height"])
            else:
                kinds["normal"] += 1; run = 0
            longest = max(longest, run)
            r = get(n["api"] + "/v1/blocks/" + base64.b64decode(h["Parent"]).hex())
        print(f"shard {s} ({n['member']}): {kinds}, longest placeholder run {longest}, placeholder heights {sorted(ph_heights)[:40]}{' ...' if len(ph_heights) > 40 else ''}")
        break
