#!/usr/bin/env python3
"""Offline negative tests of shard-demo-check.py, including the reviewed
counterexamples against scripts/shard-wallet-demo.sh (restart arrival,
failed Pong, successful Ping finality)."""
import copy
import importlib.util
import unittest
from pathlib import Path

spec = importlib.util.spec_from_file_location("dc", Path(__file__).with_name("shard-demo-check.py"))
dc = importlib.util.module_from_spec(spec)
spec.loader.exec_module(dc)

TX = "a" * 64
PLATFORM = "11" * 32
# Fixed vectors from cap/shard.MessageID, independent of the Python checker.
MESSAGE_ID = "b918460b5a01e7662a99066a66f12bfc24e5acd3562dab3134bd4f8a9a696952"


def hop(shard, block, final=False, **kw):
    h = {"shard": shard, "slot": "100", "actualSlot": "100", "role": "sent", "verified": True, "found": True, "height": "100", "block": block, "final": final}
    h.update(kw)
    return h


def transfer(final=False):
    return {"origin": 1, "tx": TX, "dst": 2, "amount": "50", "status": "credited", "final": final,
            "hops": [hop(1, "a" * 64, final), hop(2, "b" * 64, final, role="credited", height="102", slot="102", actualSlot="102")]}


def message(status="success", final=False):
    return {"origin": 1, "tx": TX, "seq": 0, "id": MESSAGE_ID, "dst": 2, "contract": "contract_pp", "status": status, "final": final,
            "result": {"status": status, "gasUsed": 10}, "hops": [hop(1, "a" * 64, final), hop(2, "b" * 64, final, role="executed", height="102", slot="102", actualSlot="102")]}


class Transfer(unittest.TestCase):
    def errs(self, v, final=False):
        return dc.check_transfer(v, 1, TX, 2, "50", final)[0]

    def test_good(self):
        self.assertEqual(self.errs(transfer()), [])
        self.assertEqual(self.errs(transfer(True), final=True), [])

    def test_hop_roles_and_actual_slots(self):
        for i in (0, 1):
            for change in ({"role": "sent" if i else "credited"}, {"actualSlot": "999"},
                           {"actualSlot": None}, {"slot": "0", "actualSlot": "0"}):
                with self.subTest(i=i, change=change):
                    v = transfer()
                    v["hops"][i].update(change)
                    self.assertTrue(self.errs(v))
                with self.subTest(i=i, change=change, kind="message"):
                    v = message("failed")
                    v["hops"][i].update(change)
                    self.assertTrue(dc.check_message(v, 1, TX, 0, 2, "contract_pp", "failed", platform=PLATFORM))

    def test_nondefault_delay(self):
        v = transfer(True)
        v["hops"][1].update(slot="130", actualSlot="130", height="130")
        self.assertEqual(dc.check_transfer(v, 1, TX, 2, "50", True, delay_slots=30)[0], [])
        self.assertTrue(self.errs(v, final=True))

    def test_schedule_is_independent_of_gateway(self):
        for mutation in ({"slot": "103", "actualSlot": "103", "height": "103"},
                         {"height": "103"}, {"block": "0" * 64}):
            for v in (transfer(True), message("success", True), message("failed", True)):
                v["hops"][1].update(mutation)
                with self.subTest(mutation=mutation, status=v["status"]):
                    if "amount" in v:
                        self.assertTrue(self.errs(v, final=True))
                    else:
                        self.assertTrue(dc.check_message(v, 1, TX, 0, 2, "contract_pp", v["status"], True, platform=PLATFORM))

    def test_restart_counterexample(self):
        # Review of 878401a: after the restart the gateway answered for
        # another transaction with a conflicting destination hop, and the
        # reduced view (status, amount, dst, blocks) was unchanged.
        v = transfer()
        v["tx"] = "b" * 64
        v["hops"][1]["conflict"] = "wrong"
        e = self.errs(v)
        self.assertTrue(any("asked" in x for x in e) and any("conflict" in x for x in e), e)
        before = dc.check_transfer(transfer(), 1, TX, 2, "50")[1]
        self.assertNotEqual(before, dc.check_transfer(v, 1, TX, 2, "50")[1])

    def test_each_field(self):
        cases = [("origin", 2), ("dst", 3), ("amount", "49"), ("status", "in_flight"), ("status", "incomplete")]
        for k, val in cases:
            v = transfer()
            v[k] = val
            self.assertTrue(self.errs(v), (k, val))

    def test_hop_evidence(self):
        for mut in [lambda v: v["hops"].pop(), lambda v: v["hops"][1].update(verified=False), lambda v: v["hops"][0].update(found=False),
                    lambda v: v["hops"][1].update(error="read"), lambda v: v["hops"][1].update(block=""), lambda v: v["hops"][1].update(shard=3),
                    lambda v: v.update(hops=[])]:
            v = transfer()
            mut(v)
            self.assertTrue(self.errs(v))

    def test_final_separate(self):
        self.assertEqual(self.errs(transfer(False)), [])  # arrival only
        self.assertTrue(self.errs(transfer(False), final=True))
        v = transfer(True)
        v["hops"][1]["final"] = False
        self.assertTrue(self.errs(v, final=True))


class Message(unittest.TestCase):
    def errs(self, v, want="success", final=False):
        return dc.check_message(v, 1, TX, 0, 2, "contract_pp", want, final, platform=PLATFORM)

    def test_good(self):
        self.assertEqual(self.errs(message()), [])
        self.assertEqual(self.errs(message("failed"), "failed"), [])
        self.assertEqual(self.errs(message(final=True), final=True), [])

    def test_message_id_binding(self):
        # Nonzero high bytes exercise the uint64 and uint32 big-endian fields.
        self.assertEqual(dc.message_id(PLATFORM, 0x100000001, TX, 0x1020304),
                         "43dc3e36c4c71a248cdd289135ddafe7c8b5c1ca4cc734b8fa1612484923cf92")
        for platform in (None, "11", "gg" * 32, "22" * 32):
            self.assertTrue(dc.check_message(message(), 1, TX, 0, 2, "contract_pp", "success", platform=platform))
        for origin, tx, seq in [(3, TX, 0), (1, "b" * 64, 0), (1, TX, 1)]:
            v = message()
            v.update(origin=origin, tx=tx, seq=seq)
            self.assertTrue(dc.check_message(v, origin, tx, seq, 2, "contract_pp", "success", platform=PLATFORM))

    def test_invalid_message_ids(self):
        for status in ("success", "failed"):
            for final in (False, True):
                for bad in (None, "0" * 64, "f" * 64, "a" * 63, "z" * 64, 123):
                    with self.subTest(status=status, final=final, bad=bad):
                        v = message(status, final)
                        if bad is None:
                            del v["id"]
                        else:
                            v["id"] = bad
                        self.assertTrue(any("message ID" in err for err in self.errs(v, status, final)))

    def test_failed_pong_counterexample(self):
        # Review of 88e0653: only the top-level status was checked.
        v = {"origin": 1, "tx": "OTHER", "seq": 3, "dst": 9, "status": "failed", "result": {"status": "success"}, "hops": []}
        e = self.errs(v, "failed")
        for part in ("asked", "target", "result.status", "hops"):
            self.assertTrue(any(part in x for x in e), (part, e))

    def test_status_contradictions(self):
        for top, res, want in [("failed", "success", "failed"), ("success", "failed", "success"), ("failed", "outOfGas", "failed"), ("success", None, "success")]:
            v = message(top)
            v["result"] = {"status": res} if res else None
            self.assertTrue(self.errs(v, want), (top, res))

    def test_ping_finality_counterexample(self):
        # Review of 878401a: final=true alone passed for a failed call.
        v = {"status": "failed", "result": {"status": "failed"}, "final": True}
        self.assertTrue(self.errs(v, final=True))
        for k, val in [("tx", "c" * 64), ("seq", 1), ("dst", 3), ("contract", "contract_x"), ("final", False), ("final", "true")]:
            v = message(final=True)
            v[k] = val
            self.assertTrue(self.errs(v, final=True), (k, val))
        v = message(final=True)
        v["result"]["status"] = "revert"
        self.assertTrue(self.errs(v, final=True))

    def test_hops(self):
        v = message()
        v["hops"][1]["conflict"] = "other branch"
        self.assertTrue(self.errs(v))
        v = message()
        v["hops"] = [v["hops"][0]]
        self.assertTrue(self.errs(v))


def unreadable(final=True):
    """Gateway answer with every member of shard 2 stopped (transfer.go)."""
    v = transfer(final)
    v.update(status="incomplete", final=False)
    v["hops"][1] = {"shard": 2, "slot": "102", "verified": False, "found": False, "final": False, "error": "destination unavailable"}
    return v


class Unreadable(unittest.TestCase):
    ev = dc.check_transfer(transfer(True), 1, TX, 2, "50", True)[1]

    def errs(self, v, final=True):
        return dc.check_unreadable(v, self.ev, final)

    def test_good(self):
        self.assertEqual(self.errs(unreadable()), [])
        self.assertEqual(self.errs(unreadable(False), final=False), [])

    def test_not_a_read_failure(self):
        # Each is a revocation, a credit or another transfer, never an outage.
        muts = {
            "still credited": lambda v: v.update(transfer(True)),
            "unknown": lambda v: v.update(status="unknown", hops=[]),
            "in flight": lambda v: (v.update(status="in_flight"), v["hops"][1].pop("error")),
            "conflict": lambda v: v["hops"][1].update(found=True, conflict="destination references another source block"),
            "no error": lambda v: v["hops"][1].pop("error"),
            "re-credit": lambda v: v["hops"][1].update(verified=True, found=True, block="c" * 64),
            "final": lambda v: v.update(final=True),
            "final missing": lambda v: v.pop("final"),
            "source moved": lambda v: v["hops"][0].update(block="c" * 64),
            "source unverified": lambda v: v["hops"][0].update(verified=False),
            "source error": lambda v: v["hops"][0].update(error="source unavailable"),
            "source slot": lambda v: v["hops"][0].update(slot="99", actualSlot="99", height="99"),
            "source finality regressed": lambda v: v["hops"][0].update(final=False),
            "destination slot": lambda v: v["hops"][1].update(slot="103"),
            "destination shard": lambda v: v["hops"][1].update(shard=3),
            "other tx": lambda v: v.update(tx="b" * 64),
            "amount": lambda v: v.update(amount="49"),
            "one hop": lambda v: v["hops"].pop(),
            "bad hop": lambda v: v.update(hops=[v["hops"][0], "x"]),
        }
        for name, mut in muts.items():
            with self.subTest(name):
                v = unreadable()
                mut(v)
                self.assertTrue(self.errs(v), name)

    def test_source_finality_only_when_it_was_final(self):
        v = unreadable(False)
        self.assertEqual(self.errs(v, final=False), [])
        self.assertTrue(self.errs(v, final=True))


def tracking(*stages, tx=TX):
    hist = []
    for st in stages:
        name, *flags = st.split("!")
        status = {"included": "in_flight", "arrived": "credited", "final": "credited"}.get(name, name)
        blocks = ["a" * 64] if name in ("included", "incomplete") else ["a" * 64, "b" * 64]
        hist.append({"stage": name, "status": status, "blocks": blocks, **{f: True for f in flags}})
    stage = hist[-1]["stage"] if hist else ""
    return {"origin": 1, "tx": tx, "stage": stage, "history": hist, "reached": True,
            "status": unreadable() if stage == "incomplete" else transfer(stage == "final")}


class Tracking(unittest.TestCase):
    def test_good(self):
        self.assertEqual(dc.check_tracking(tracking("incomplete"), 1, TX, "incomplete"), [])
        self.assertEqual(dc.check_tracking(tracking("final"), 1, TX.upper(), "final"), [])

    def test_direct_final_on_arrival(self):
        for stages in [("final",), ("included", "final"), ("arrived",), ("included", "arrived")]:
            self.assertEqual(dc.check_tracking(tracking(*stages), 1, TX, "arrival"), [])
        self.assertTrue(dc.check_tracking(tracking("final!revoked"), 1, TX, "arrival"))

    def test_history_block_identity_and_order(self):
        src, dst, other = "a" * 64, "b" * 64, "f" * 64
        for stage in ("arrived", "final"):
            for blocks in (None, [], src, [src], [src, dst, other], [dst, src], [src, src],
                           [other, dst], [src, other], [src, "0" * 64], [src, "bad"]):
                with self.subTest(stage=stage, blocks=blocks):
                    v = tracking(stage)
                    if blocks is None:
                        del v["history"][-1]["blocks"]
                    else:
                        v["history"][-1]["blocks"] = blocks
                    self.assertTrue(dc.check_tracking(v, 1, TX, "arrival" if stage == "arrived" else "final"))

    def test_source_only_events(self):
        for stages, pattern in [(("included", "arrived"), "arrival"), (("included", "final"), "arrival"),
                                (("incomplete",), "incomplete")]:
            for blocks in ([], ["f" * 64], ["a" * 64, "b" * 64]):
                with self.subTest(stages=stages, blocks=blocks):
                    v = tracking(*stages)
                    v["history"][0]["blocks"] = blocks
                    self.assertTrue(dc.check_tracking(v, 1, TX, pattern))

    def test_inclusion_status(self):
        v = tracking("included", "arrived")
        v["history"][0]["status"] = "credited"
        self.assertTrue(dc.check_tracking(v, 1, TX, "arrival"))

    def test_history_must_match_observed_hops(self):
        for field, val in (("verified", False), ("block", "c" * 64)):
            v = tracking("final")
            v["status"]["hops"][1][field] = val
            self.assertTrue(dc.check_tracking(v, 1, TX, "final"))
        v = tracking("final")
        v["history"][0]["status"] = "incomplete"
        self.assertTrue(dc.check_tracking(v, 1, TX, "final"))

    def test_rejects(self):
        for v, want in [(tracking("arrived"), "final"), (tracking("incomplete", "final"), "final"),
                        (tracking("incomplete!revoked"), "incomplete"),
                        (tracking("incomplete!revoked!arrivalRevoked"), "incomplete"),
                        (tracking("final!recredited"), "final"), (tracking("final", tx="b" * 64), "final"),
                        (tracking(), "final"), ({**tracking("final"), "stage": "arrived"}, "final"),
                        ({**tracking("final"), "origin": 2}, "final")]:
            with self.subTest(v=v):
                self.assertTrue(dc.check_tracking(v, 1, TX, want))


if __name__ == "__main__":
    unittest.main()
