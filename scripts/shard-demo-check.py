#!/usr/bin/env python3
"""Strict checks of gateway tracking answers for scripts/shard-wallet-demo.sh
(shard 10 acceptance). A status word alone proves nothing: the answer must
be about the requested transaction, carry verified evidence for every hop
of the adjacent route, and its fields must agree with each other.

usage:
  shard-demo-check.py transfer <answer.json> <origin> <tx> <dst> <amount> [--final]
      /v1/transfers/{origin}/{tx}: credited, prints the evidence (origin, tx,
      dst, amount and each hop's shard, slot and processing block) that must
      survive a restart unchanged.
  shard-demo-check.py message <answer.json> <origin> <tx> <seq> <dst> <contract> <success|failed> [--final]
      /v1/messages/{origin}/{tx}/{seq}: the target consumed this message and
      recorded the wanted outcome (a failed call is result.status "failed").
--final additionally requires final == true and every hop final; without
it finality is not judged (arrival and finality are reported separately).
Exit 1 with the reasons on any mismatch.
"""
import json
import sys


def _hops(v, origin, dst, errs, final):
    hops = v.get("hops")
    if not isinstance(hops, list) or len(hops) != 2:
        errs.append(f"want 2 hops (adjacent {origin}->{dst}), got {hops!r:.80}")
        return []
    if [h.get("shard") for h in hops] != [origin, dst]:
        errs.append(f"hop shards {[h.get('shard') for h in hops]}, want {[origin, dst]}")
    for i, h in enumerate(hops):
        if h.get("found") is not True or h.get("verified") is not True:
            errs.append(f"hop {i} not found and verified: found={h.get('found')} verified={h.get('verified')}")
        if h.get("conflict") or h.get("error"):
            errs.append(f"hop {i} conflict={h.get('conflict')!r} error={h.get('error')!r}")
        if not h.get("block") or not str(h.get("height", "0")).isdigit() or int(h.get("height", 0)) <= 0:
            errs.append(f"hop {i} has no processing block")
        if final and h.get("final") is not True:
            errs.append(f"hop {i} not final")
    return hops


def check_transfer(v, origin, tx, dst, amount, final=False):
    errs = []
    if v.get("origin") != origin or str(v.get("tx", "")).lower() != tx.lower():
        errs.append(f"answer is about {v.get('origin')}/{v.get('tx')}, asked {origin}/{tx}")
    if v.get("dst") != dst or str(v.get("amount")) != str(amount):
        errs.append(f"dst/amount {v.get('dst')}/{v.get('amount')}, want {dst}/{amount}")
    if v.get("status") != "credited":
        errs.append(f"status {v.get('status')!r}, want credited")
    if final and v.get("final") is not True:
        errs.append(f"final {v.get('final')!r}, want true")
    hops = _hops(v, origin, dst, errs, final)
    evidence = {"origin": v.get("origin"), "tx": str(v.get("tx", "")).lower(), "dst": v.get("dst"), "amount": str(v.get("amount")),
                "status": v.get("status"), "hops": [[h.get("shard"), str(h.get("slot")), str(h.get("height")), h.get("block")] for h in hops]}
    return errs, evidence


def check_message(v, origin, tx, seq, dst, contract, want, final=False):
    errs = []
    if v.get("origin") != origin or str(v.get("tx", "")).lower() != tx.lower() or v.get("seq") != seq:
        errs.append(f"answer is about {v.get('origin')}/{v.get('tx')}/{v.get('seq')}, asked {origin}/{tx}/{seq}")
    if v.get("dst") != dst or v.get("contract") != contract:
        errs.append(f"target {v.get('dst')}/{v.get('contract')}, want {dst}/{contract}")
    result = v.get("result") or {}
    if v.get("status") != want:
        errs.append(f"status {v.get('status')!r}, want {want}")
    if result.get("status") != want:
        errs.append(f"result.status {result.get('status')!r} disagrees with wanted {want}")
    if final and v.get("final") is not True:
        errs.append(f"final {v.get('final')!r}, want true")
    _hops(v, origin, dst, errs, final)
    return errs


def main(argv):
    final = "--final" in argv
    args = [a for a in argv if a != "--final"]
    kind, path = args[0], args[1]
    with open(path) as f:
        v = json.load(f)
    if kind == "transfer":
        errs, ev = check_transfer(v, int(args[2]), args[3], int(args[4]), args[5], final)
        print(json.dumps(ev, sort_keys=True))
    elif kind == "message":
        errs = check_message(v, int(args[2]), args[3], int(args[4]), int(args[5]), args[6], args[7], final)
    else:
        sys.exit(f"unknown check {kind}")
    if errs:
        print("FAIL " + "; ".join(errs), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
