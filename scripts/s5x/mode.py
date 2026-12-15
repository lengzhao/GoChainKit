"""Record the mode each node actually runs: voter options from the graph it
loaded (node.yaml) and whether its support-finality tracker answers.
Usage: mode.py <network.json> <label> [member ...]"""
import json, re, sys, time, urllib.request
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
        print(f"{time.strftime('%T')} [{label}] {n['member']}: voter gating={gating.group(1) if gating else 'finality'} noVotes={novotes} support-finality={tracker}", flush=True)
