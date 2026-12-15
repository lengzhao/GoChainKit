"""Record the mode each node actually runs: voter options from the graph it
loaded (node.yaml) and whether its support-finality tracker answers.
Usage: mode.py <network.json> <label> [member ...]"""
import base64, json, re, sys, time, urllib.request
net = json.load(open(sys.argv[1]))
label, only = sys.argv[2], set(sys.argv[3:])
for sh in net["shards"]:
    for n in sh["nodes"]:
        if only and n["member"] not in only:
            continue
        y = open(n["config"]).read()
        gating = re.search(r"gating: (\w+)", y); novotes = "noVotes: true" in y
        try:
            r = json.load(urllib.request.urlopen(n["api"] + "/v1/finality/support", timeout=2))
            tracker = f"loaded (final {r['height']})"
        except Exception as e:
            tracker = "absent" if "404" in str(e) else f"unreachable ({e})"
        # Finality rule actually in force: the head's finality field carries
        # Prepares/Commits tallies under BS2P, FFG certificates otherwise.
        try:
            r = json.load(urllib.request.urlopen(n["api"] + "/v1/chain/head", timeout=2))
            fin = json.loads(base64.b64decode(r["data"]))["Header"].get("Finality")
            raw = base64.b64decode(fin).decode() if fin else ""
            rule = "bs2p" if '"Prepares"' in raw else ("ffg" if raw else "none")
        except Exception as e:
            rule = "unknown"
        bv = "block-voter" if "protocol/composed/poa/block-voter" in y else "-"
        if "protocol/composed/poa/placeholder" in y:
            bv += " placeholder-worker noTimeouts=" + str("noTimeouts: true" in y)
        print(f"{time.strftime('%T')} [{label}] {n['member']}: voter gating={gating.group(1) if gating else 'finality'} noVotes={novotes} {bv} head-finality={rule} support-finality={tracker}", flush=True)
