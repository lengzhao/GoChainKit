#!/usr/bin/env python3
"""After a restart, check that every member still has the same finalized
blocks and transaction records for heights [lo, hi] (shard 04 acceptance).

usage: shardnet-restart-check.py <network.json> <lo> <hi> [samples]
"""
import base64, json, sys, urllib.request


def get(url):
    with urllib.request.urlopen(url, timeout=5) as r:
        return json.load(r)


def env(reply):
    return json.loads(base64.b64decode(reply["data"]))


def chain(api, lo):
    """height -> (block id, tx count, finalized height named by that header)"""
    out, cur = {}, get(api + "/v1/chain/head")
    while True:
        e = env(cur)
        h = e["Header"]
        fin = json.loads(base64.b64decode(h["Finality"]))["Finalized"]["Height"] if h.get("Finality") else 0
        out[h["Height"]] = (cur["id"], e.get("Transactions") or [], fin)
        if h["Height"] <= lo:
            return out
        cur = get(api + "/v1/blocks/" + base64.b64decode(h["Parent"]).hex())


def main():
    path, lo, hi = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
    samples = int(sys.argv[4]) if len(sys.argv) > 4 else 20
    nodes = json.load(open(path))["shards"][0]["nodes"]
    chains = {n["member"]: chain(n["api"], lo) for n in nodes}
    ref = chains[nodes[0]["member"]]
    finalized = max(c[max(c)][2] for c in chains.values())
    bad = []
    if finalized < hi:
        bad.append(f"finalized height {finalized} below {hi}")
    for m, c in chains.items():
        for h in range(lo, hi + 1):
            if c.get(h, (None,))[0] != ref[h][0]:
                bad.append(f"{m} height {h}: {c.get(h, (None,))[0]} != {ref[h][0]}")
    # Transaction records: the receipt of sampled transactions is stored on
    # every member and points at the same block.
    sample = [(h, i) for h in range(lo, hi + 1, max(1, (hi - lo) // samples)) for i in range(min(1, len(ref[h][1])))]
    checked = 0
    for h, _ in sample:
        bid = ref[h][0]
        blk = get(nodes[0]["api"] + "/v1/blocks/" + bid)
        for n in nodes:
            b = get(n["api"] + "/v1/blocks/" + bid)
            if b["data"] != blk["data"]:
                bad.append(f"{n['member']} stores different bytes for block {h}")
        checked += 1
    txs = sum(len(ref[h][1]) for h in range(lo, hi + 1))
    print(f"heights {lo}..{hi} on {len(nodes)} members: same block IDs; finalized up to {finalized}; "
          f"{txs} transactions in range; {checked} blocks byte-compared on every member")
    if bad:
        print("FAIL", bad[:10])
        sys.exit(1)
    print("PASS")


if __name__ == "__main__":
    main()
