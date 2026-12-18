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
Message checks require DEMO_PLATFORM_ID from the local network.json.
--final additionally requires final == true and every hop final; without
it finality is not judged (arrival and finality are reported separately).
Exit 1 with the reasons on any mismatch.
"""
import hashlib
import json
import os
import re
import sys


def _hops(v, origin, dst, errs, final, target_role, delay_slots):
    hops = v.get("hops")
    if not isinstance(hops, list) or len(hops) != 2:
        errs.append(f"want 2 hops (adjacent {origin}->{dst}), got {hops!r:.80}")
        return []
    if not all(isinstance(h, dict) for h in hops):
        errs.append("invalid hop")
        return []
    if [h.get("shard") for h in hops] != [origin, dst]:
        errs.append(f"hop shards {[h.get('shard') for h in hops]}, want {[origin, dst]}")
    for i, h in enumerate(hops):
        if h.get("role") != ("sent" if i == 0 else target_role):
            errs.append(f"hop {i} unexpected role {h.get('role')!r}")
        slot = str(h.get("slot"))
        if not re.fullmatch(r"[1-9][0-9]*", slot) or str(h.get("actualSlot")) != slot:
            errs.append(f"hop {i} invalid slot {slot} or actualSlot {h.get('actualSlot')!r}")
        if h.get("found") is not True or h.get("verified") is not True:
            errs.append(f"hop {i} not found and verified: found={h.get('found')} verified={h.get('verified')}")
        if h.get("conflict") or h.get("error"):
            errs.append(f"hop {i} conflict={h.get('conflict')!r} error={h.get('error')!r}")
        if not re.fullmatch(r"[a-f0-9]{64}", str(h.get("block"))) or h.get("block") == "0" * 64:
            errs.append(f"hop {i} has no processing block")
        if final and h.get("final") is not True:
            errs.append(f"hop {i} not final")
        # Both demo shards start at genesis, so their activation slots are zero.
        if str(h.get("height")) != slot:
            errs.append(f"hop {i} height {h.get('height')} does not match slot {slot}")
    if not errs and (delay_slots <= 0 or int(hops[1]["slot"]) != int(hops[0]["slot"]) + delay_slots):
        errs.append(f"destination slot does not match configured delay of {delay_slots} slots")
    return hops


def check_transfer(v, origin, tx, dst, amount, final=False, delay_slots=2):
    errs = []
    if v.get("origin") != origin or str(v.get("tx", "")).lower() != tx.lower():
        errs.append(f"answer is about {v.get('origin')}/{v.get('tx')}, asked {origin}/{tx}")
    if v.get("dst") != dst or str(v.get("amount")) != str(amount):
        errs.append(f"dst/amount {v.get('dst')}/{v.get('amount')}, want {dst}/{amount}")
    if v.get("status") != "credited":
        errs.append(f"status {v.get('status')!r}, want credited")
    if final and v.get("final") is not True:
        errs.append(f"final {v.get('final')!r}, want true")
    hops = _hops(v, origin, dst, errs, final, "credited", delay_slots)
    evidence = {"origin": v.get("origin"), "tx": str(v.get("tx", "")).lower(), "dst": v.get("dst"), "amount": str(v.get("amount")),
                "status": v.get("status"), "hops": [[h.get("shard"), str(h.get("slot")), str(h.get("height")), h.get("block")] for h in hops]}
    return errs, evidence


def message_id(platform, origin, tx, seq):
    """Mirror cap/shard.MessageID using only the local layout and requested route."""
    for name, value in (("platform", platform), ("transaction", tx)):
        if not isinstance(value, str) or not re.fullmatch(r"[0-9a-fA-F]{64}", value):
            raise ValueError(f"invalid {name} ID")
    if type(origin) is not int or not 0 < origin < 2**64 or type(seq) is not int or not 0 <= seq < 2**32:
        raise ValueError("invalid origin or sequence")
    payload = (b"gochainkit/shard/msg/v1\x00" + bytes.fromhex(platform) + origin.to_bytes(8, "big")
               + bytes.fromhex(tx) + seq.to_bytes(4, "big"))
    return hashlib.sha256(payload).hexdigest()


def check_message(v, origin, tx, seq, dst, contract, want, final=False, delay_slots=2, *, platform=None):
    errs = []
    try:
        expected = message_id(platform, origin, tx, seq)
    except ValueError as exc:
        return [f"cannot verify message ID: {exc}"]
    if v.get("id") != expected:
        errs.append(f"message ID {v.get('id')!r}, want {expected}")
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
    _hops(v, origin, dst, errs, final, "executed", delay_slots)
    return errs


def main(argv):
    delay_slots = int(os.environ.get("DEMO_DELAY_SLOTS", "2"))
    final = "--final" in argv
    args = [a for a in argv if a != "--final"]
    kind, path = args[0], args[1]
    with open(path) as f:
        v = json.load(f)
    if kind == "transfer":
        errs, ev = check_transfer(v, int(args[2]), args[3], int(args[4]), args[5], final, delay_slots)

    elif kind == "message":
        errs = check_message(v, int(args[2]), args[3], int(args[4]), int(args[5]), args[6], args[7], final, delay_slots,
                             platform=os.environ.get("DEMO_PLATFORM_ID"))
    else:
        sys.exit(f"unknown check {kind}")
    if errs:
        print("FAIL " + "; ".join(errs), file=sys.stderr)
        return 1
    if kind == "message":
        ev = {k: v.get(k) for k in ("origin", "tx", "seq", "id", "dst", "contract", "result", "status")}
        ev["hops"] = [[h["shard"], str(h["slot"]), str(h["height"]), h["block"]] for h in v["hops"]]
    print(json.dumps(ev, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
