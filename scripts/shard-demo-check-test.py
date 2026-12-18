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


def hop(shard, block, final=False, **kw):
    h = {"shard": shard, "slot": "100", "actualSlot": "100", "role": "sent", "verified": True, "found": True, "height": "100", "block": block, "final": final}
    h.update(kw)
    return h


def transfer(final=False):
    return {"origin": 1, "tx": TX, "dst": 2, "amount": "50", "status": "credited", "final": final,
            "hops": [hop(1, "a" * 64, final), hop(2, "b" * 64, final, role="credited", height="102", slot="102", actualSlot="102")]}


def message(status="success", final=False):
    return {"origin": 1, "tx": TX, "seq": 0, "dst": 2, "contract": "contract_pp", "status": status, "final": final,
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
                    self.assertTrue(dc.check_message(v, 1, TX, 0, 2, "contract_pp", "failed"))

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
                        self.assertTrue(dc.check_message(v, 1, TX, 0, 2, "contract_pp", v["status"], True))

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
        return dc.check_message(v, 1, TX, 0, 2, "contract_pp", want, final)

    def test_good(self):
        self.assertEqual(self.errs(message()), [])
        self.assertEqual(self.errs(message("failed"), "failed"), [])
        self.assertEqual(self.errs(message(final=True), final=True), [])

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


if __name__ == "__main__":
    unittest.main()
