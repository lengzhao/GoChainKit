# Every 2 s: head height, finalized height and state root prefix of every
# member -> one line per sample: "HH:MM:SS elapsed member:height:final:root ...".
import json, sys, time, base64, urllib.request
net = json.load(open(sys.argv[1])); out = open(sys.argv[2], "a"); start = time.time()
while True:
    row = []
    for sh in net["shards"]:
        for n in sh["nodes"]:
            try:
                r = json.load(urllib.request.urlopen(n["api"] + "/v1/chain/head", timeout=1))
                h = json.loads(base64.b64decode(r["data"]))["Header"]
                fin = h.get("Finality")
                f = json.loads(base64.b64decode(fin))["Finalized"]["Height"] if fin else 0
                try:  # S5x non-root shards report signer finality here
                    f = json.load(urllib.request.urlopen(n["api"] + "/v1/finality/support", timeout=1))["height"]
                except Exception:
                    pass
                root = base64.b64decode(h["StateRoot"]).hex()[:12]
                row.append(f"{n['member']}:{h['Height']}:{f}:{root}")
            except Exception:
                row.append(f"{n['member']}:-:-:-")
    out.write(f"{time.strftime('%H:%M:%S')} {int(time.time()-start)} " + " ".join(row) + "\n"); out.flush()
    time.sleep(2)
