#!/usr/bin/env python3
"""Check that every member of every shard still holds the same finalized
blocks and transaction receipts for heights [lo, hi] (shard 04 / shard 10
restart acceptance).

usage: shardnet-restart-check.py <network.json> <lo> <hi> [samples]
           [--shard N] [--save evidence.json] [--compare evidence.json]

Per shard, for every member separately:
  * the finalized checkpoint named by the member's own head covers hi, and
    its block ID is the reference chain's block at that height (a lagging
    replica or a checkpoint on another branch fails; heights are never
    summarized with max);
  * the block IDs at heights lo..hi equal the reference chain's;
  * sampled blocks are byte-identical;
  * the receipt of each sampled transaction is found and points at the
    block (and index) that holds it.
--save writes the block IDs of lo..hi and the sampled receipts' blocks;
--compare requires a later run (for example after a restart) to see exactly
the same blocks and receipt blocks.
"""
import base64
import hashlib
import json
from pathlib import Path
import sys
import urllib.request

TX_PREFIX = b"gochainkit/account/tx/v4\x00"


def get(url):
    with urllib.request.urlopen(url, timeout=5) as r:
        return json.load(r)


def env(reply):
    return json.loads(base64.b64decode(reply["data"]))


def finality(header):
    if not header.get("Finality"):
        return 0, ""
    f = json.loads(base64.b64decode(header["Finality"]))["Finalized"]
    return f["Height"], base64.b64decode(f["ID"]).hex() if f.get("ID") else ""


def chain(api, lo):
    """height -> (block id, transactions) of a member's canonical chain down
    to lo, plus the (height, id) checkpoint its head finalizes."""
    out, cur = {}, get(api + "/v1/chain/head")
    fin = finality(env(cur)["Header"])
    while True:
        e = env(cur)
        h = e["Header"]
        out[h["Height"]] = (cur["id"], e.get("Transactions") or [])
        if h["Height"] <= lo:
            return out, fin
        parent = base64.b64decode(h["Parent"]).hex()
        cur = get(api + "/v1/blocks/" + parent)
        if cur["id"] != parent or env(cur)["Header"]["Height"] != h["Height"] - 1:
            raise ValueError(f"broken parent link at height {h['Height']}")


def chain_binding(api):
    """The chain binding transaction IDs are derived under (/v1/node)."""
    version = get(api + "/v1/node")["protocol"]["version"]
    if not version.startswith("1/"):
        raise ValueError(f"protocol version {version!r} carries no chain binding")
    return bytes.fromhex(version[2:])


def tx_id(binding, data_b64):
    raw = base64.b64decode(data_b64)
    return hashlib.sha256(TX_PREFIX + binding + raw).hexdigest()


def check_shard(nodes, lo, hi, samples):
    """Returns (failures, evidence, summary) for one shard's members."""
    bad = []
    members = sorted(n["member"] for n in nodes)
    if not nodes or len(set(members)) != len(nodes) or len({n["api"] for n in nodes}) != len(nodes):
        return ["missing or duplicate members or endpoints"], {}, "invalid layout"
    chains, fins = {}, {}
    for n in nodes:
        try:
            chains[n["member"]], fins[n["member"]] = chain(n["api"], lo)
        except Exception as e:  # unreachable member: it cannot prove anything
            bad.append(f"{n['member']}: {e}")
    if not chains:
        return bad, {}, "no member reachable"
    ref_member = max(chains, key=lambda m: max(chains[m]))
    ref = chains[ref_member]
    for h in range(lo, hi + 1):
        if h not in ref:
            bad.append(f"{ref_member} has no block at height {h}")
            return bad, {}, ""
    for m, c in chains.items():
        fh, fid = fins[m]
        if fh < hi:
            bad.append(f"{m} finalized height {fh} below {hi}")
        elif fid != c.get(fh, (None,))[0] or c.get(fh, (None,))[0] != ref.get(fh, (None,))[0]:
            bad.append(f"{m} finalized checkpoint {fh}/{fid[:16]} is not the reference block at that height")
        for h in range(lo, hi + 1):
            if c.get(h, (None,))[0] != ref[h][0]:
                bad.append(f"{m} height {h}: {c.get(h, (None,))[0]} != {ref[h][0]}")
    if bad:
        return bad, {}, "inconsistent or unavailable replica"
    binding = chain_binding(nodes[0]["api"])
    step = max(1, (hi - lo) // max(1, samples))
    receipts, compared = {}, 0
    for h in range(lo, hi + 1, step):
        bid, txs = ref[h]
        blk = get(nodes[0]["api"] + "/v1/blocks/" + bid)
        for n in nodes:
            try:
                reply = get(n["api"] + "/v1/blocks/" + bid)
                same = reply["id"] == bid and reply["data"] == blk["data"]
            except Exception as e:
                bad.append(f"{n['member']} block {h}: {e}")
                continue
            if not same:
                bad.append(f"{n['member']} stores different bytes for block {h}")
        compared += 1
        for i, data in enumerate(txs[:2]):
            tid = tx_id(binding, data)
            receipts[tid] = bid
            for n in nodes:
                try:
                    r = get(n["api"] + "/v1/receipts/" + tid)
                except Exception as e:
                    bad.append(f"{n['member']} receipt {tid[:16]}: {e}")
                    continue
                if r.get("id") != tid:
                    bad.append(f"{n['member']} receipt {tid[:16]} returned transaction {r.get('id')!r}")
                if r.get("blockId") != bid or str(r.get("index")) != str(i):
                    bad.append(f"{n['member']} receipt {tid[:16]} in block {r.get('blockId', '')[:16]}#{r.get('index')}, want {bid[:16]}#{i}")
    evidence = {
        "members": members,
        "finalized": {m: height for m, (height, _) in fins.items()},
        "blocks": {str(h): ref[h][0] for h in range(lo, hi + 1)},
        "receipts": receipts,
    }
    txs = sum(len(ref[h][1]) for h in range(lo, hi + 1))
    low = min(f[0] for f in fins.values())
    summary = (f"heights {lo}..{hi} on {len(chains)}/{len(nodes)} members: lowest member finality {low}; "
               f"{txs} transactions in range; {compared} blocks byte-compared; {len(receipts)} receipts checked on every member")
    return bad, evidence, summary


def compare(saved, now):
    bad = []
    if not saved or set(saved) != set(now):
        return ["missing or different shards in restart evidence"]
    for s, ev in saved.items():
        cur = now.get(s)
        if not cur or not ev.get("blocks"):
            bad.append(f"shard {s} missing block evidence")
            continue
        if "members" in ev and ev["members"] != cur.get("members"):
            bad.append(f"shard {s} member set changed across restart")
        for member, height in ev.get("finalized", {}).items():
            if cur.get("finalized", {}).get(member, -1) < height:
                bad.append(f"shard {s} member {member} finality regressed below {height}")
        for h, bid in ev["blocks"].items():
            if h in cur["blocks"] and cur["blocks"][h] != bid:
                bad.append(f"shard {s} height {h}: {cur['blocks'][h][:16]} now, {bid[:16]} before")
            elif h not in cur["blocks"]:
                bad.append(f"shard {s} height {h} outside this window")
        for tid, bid in ev["receipts"].items():
            if tid not in cur["receipts"]:
                bad.append(f"shard {s} receipt {tid[:16]} missing from current sample")
            elif cur["receipts"][tid] != bid:
                bad.append(f"shard {s} receipt {tid[:16]} moved to {cur['receipts'][tid][:16]}")
    return bad


def main(argv):
    args, opts = [], {}
    it = iter(argv)
    for a in it:
        if a in ("--shard", "--save", "--compare"):
            opts[a] = next(it)
        else:
            args.append(a)
    path, lo, hi = args[0], int(args[1]), int(args[2])
    samples = int(args[3]) if len(args) > 3 else 20
    shards = json.loads(Path(path).read_text())["shards"]
    if "--shard" in opts:
        shards = [s for s in shards if s["id"] == int(opts["--shard"])]
    if not shards or len({s["id"] for s in shards}) != len(shards) or not 0 <= lo <= hi or samples <= 0:
        print("FAIL invalid shard selection, height range or sample count")
        return 1
    bad, evidence = [], {}
    for s in shards:
        b, ev, summary = check_shard(s["nodes"], lo, hi, samples)
        print(f"shard {s['id']}: {summary}")
        bad += [f"shard {s['id']}: {x}" for x in b]
        evidence[str(s["id"])] = ev
    if not bad and "--compare" in opts:
        bad += compare(json.loads(Path(opts["--compare"]).read_text()), evidence)
    if bad:
        print("FAIL", bad[:10])
        return 1
    if "--save" in opts:
        Path(opts["--save"]).write_text(json.dumps(evidence, indent=1))
    print("PASS")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
