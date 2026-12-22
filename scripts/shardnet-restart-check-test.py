#!/usr/bin/env python3
"""Offline tests of shardnet-restart-check.py against a fake member API."""
import base64
import shard_wire
import contextlib
import importlib.util
import io
import json
import tempfile
import unittest
from pathlib import Path

spec = importlib.util.spec_from_file_location("rc", Path(__file__).with_name("shardnet-restart-check.py"))
rc = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rc)

BINDING = bytes(range(32))
b64 = lambda b: base64.b64encode(b).decode()


def bid(h, branch="m"):
    return f"{branch}{h:02d}".encode().hex().ljust(64, "0")


class Net:
    """Members with a chain of heights 0..top; each member's head names its
    own finalized checkpoint (height, branch)."""

    def __init__(self, top=11, members=("a", "b")):
        self.top, self.members = top, list(members)
        self.fin = {m: (10, "m") for m in members}
        self.override = {}  # (member, height) -> block id
        self.receipts = {}  # (member, tx id) -> reply or None
        self.tx = {h: [b64(shard_wire.dumps({"Nonce": h}))] for h in range(top + 1)}

    def block_id(self, m, h):
        return self.override.get((m, h), bid(h))

    def envelope(self, m, h):
        fh, br = self.fin[m]
        parent = bid(fh, br) if h == fh + 1 else self.block_id(m, h - 1)
        hd = {"Type": 1, "Version": 1, "NeighborRefs": [bytes(32)] * 3, "Height": h, "ParentHash": bytes.fromhex(parent) if h else b"",
              "Committee": bytes([0, 1]) + bytes(32), "ChainID": BINDING,
              "ProducerIndex": 0 if h == fh + 1 else None}
        block = {"Header": hd, "Transactions": [base64.b64decode(x) for x in self.tx[h]], "Signature": b"\x01" if h == fh + 1 else None}
        return {"id": self.block_id(m, h), "data": b64(shard_wire.dumps(block))}

    def get(self, url):
        api, path = url.split("/v1/", 1)
        m = api.rsplit("/", 1)[-1]
        if path == "node":
            return {"protocol": {"version": "1/" + BINDING.hex()}}
        if path == "chain/head":
            return self.envelope(m, self.top)
        if path.startswith("blocks/"):
            want = path.split("/")[1]
            for h in range(self.top + 1):
                if self.block_id(m, h) == want:
                    return self.envelope(m, h)
            raise KeyError("404 " + want)
        if path.startswith("receipts/"):
            tid = path.split("/")[1]
            if (m, tid) in self.receipts:
                r = self.receipts[(m, tid)]
                if r is None:
                    raise KeyError("404 receipt")
                return r
            for h in range(self.top + 1):
                for i, d in enumerate(self.tx[h]):
                    if rc.tx_id(BINDING, d) == tid:
                        return {"id": tid, "blockId": self.block_id(m, h), "index": str(i)}
            raise KeyError("404 receipt")
        raise KeyError(url)

    def layout(self, tmp):
        p = Path(tmp) / "network.json"
        p.write_text(json.dumps({"shards": [{"id": 1, "nodes": [{"member": m, "api": f"http://x/{m}"} for m in self.members]}]}))
        return str(p)


class RestartCheck(unittest.TestCase):
    def run_check(self, net, *extra, lo=10, hi=10):
        rc.get = net.get
        with tempfile.TemporaryDirectory() as tmp, contextlib.redirect_stdout(io.StringIO()) as out:
            code = rc.main([net.layout(tmp), str(lo), str(hi), *extra])
        return code, out.getvalue()

    def test_pass(self):
        self.assertEqual(self.run_check(Net())[0], 0)

    def test_empty_selection_and_invalid_windows(self):
        for args in [("--shard", "99"), ("0",)]:
            self.assertEqual(self.run_check(Net(), *args)[0], 1)
        self.assertEqual(self.run_check(Net(), lo=11, hi=10)[0], 1)
        self.assertEqual(self.run_check(Net(members=()))[0], 1)
        self.assertEqual(self.run_check(Net(members=("a", "a")))[0], 1)

    def test_receipt_identity(self):
        tid = rc.tx_id(BINDING, Net().tx[5][0])
        for extra in [{}, {"id": "ff" * 32}]:
            net = Net()
            net.receipts["b", tid] = dict(extra, blockId=bid(5), index="0")
            self.assertEqual(self.run_check(net, lo=5)[0], 1)

    def test_changed_sampling_must_not_drop_old_receipts(self):
        with tempfile.TemporaryDirectory() as tmp:
            saved = str(Path(tmp) / "before.json")
            self.assertEqual(self.run_check(Net(), "--save", saved, lo=5)[0], 0)
            before = Path(saved).read_bytes()
            code, out = self.run_check(Net(), "1", "--compare", saved, "--save", saved, lo=5)
            self.assertEqual(code, 1)
            self.assertIn("receipt", out)
            self.assertEqual(Path(saved).read_bytes(), before)

    def test_finality_must_not_regress_even_above_window(self):
        net = Net()
        with tempfile.TemporaryDirectory() as tmp:
            saved = str(Path(tmp) / "before.json")
            self.assertEqual(self.run_check(net, "--save", saved, lo=5, hi=8)[0], 0)
            net.fin["b"] = (9, "m")
            code, out = self.run_check(net, "--compare", saved, lo=5, hi=8)
            self.assertEqual(code, 1)
            self.assertIn("regressed", out)

    def test_member_cannot_disappear_after_restart(self):
        with tempfile.TemporaryDirectory() as tmp:
            saved = str(Path(tmp) / "before.json")
            self.assertEqual(self.run_check(Net(), "--save", saved)[0], 0)
            self.assertEqual(self.run_check(Net(members=("a",)), "--compare", saved)[0], 1)

    def test_lagging_replica_fails(self):
        # The counterexample: heads (10,9) passed under max(); every replica
        # must cover the window on its own.
        for fins in [((10, "m"), (9, "m")), ((9, "m"), (9, "m"))]:
            net = Net()
            net.fin = dict(zip(net.members, fins))
            code, out = self.run_check(net)
            self.assertEqual(code, 1, fins)
            self.assertIn("finalized height 9 below 10", out)

    def test_checkpoint_on_another_branch_fails(self):
        net = Net()
        net.fin["b"] = (10, "x")
        net.override[("b", 10)] = bid(10, "x")
        code, out = self.run_check(net)
        self.assertEqual(code, 1)
        self.assertIn("not the reference block", out)

    def test_different_block_fails(self):
        net = Net()
        net.override[("b", 10)] = bid(10, "x")
        net.override[("b", 11)] = bid(11, "x")
        self.assertEqual(self.run_check(net)[0], 1)

    def test_missing_or_moved_receipt_fails(self):
        tid = rc.tx_id(BINDING, Net().tx[10][0])
        for reply in (None, {"id": tid, "blockId": bid(9), "index": "0"}, {"id": tid, "blockId": bid(10), "index": "1"}):
            net = Net()
            net.receipts[("b", tid)] = reply
            code, out = self.run_check(net)
            self.assertEqual(code, 1, reply)
            self.assertIn("receipt", out)

    def test_compare_across_restart(self):
        net = Net()
        with tempfile.TemporaryDirectory() as tmp:
            ev = str(Path(tmp) / "ev.json")
            self.assertEqual(self.run_check(net, "--save", ev)[0], 0)
            self.assertEqual(self.run_check(net, "--compare", ev)[0], 0)
            # After the restart every member moved to another block at 10
            # (consistent with each other, but not what was finalized before).
            moved = Net()
            for m in moved.members:
                moved.override[(m, 10)] = bid(10, "y")
                moved.override[(m, 11)] = bid(11, "y")
                moved.fin[m] = (10, "y")
            code, out = self.run_check(moved, "--compare", ev)
            self.assertEqual(code, 1)
            self.assertIn("before", out)

    def test_tx_id_matches_go(self):
        # model/account.Wrap: sha256("gochainkit/account/tx/v1\\x00" || chain || CBOR)
        import hashlib
        raw = bytes.fromhex("a1654e6f6e636501")
        self.assertEqual(rc.tx_id(BINDING, b64(raw)), hashlib.sha256(b"gochainkit/account/tx/v1\x00" + BINDING + raw).hexdigest())


class WireTest(unittest.TestCase):
    def test_fields(self):
        raw = bytes.fromhex("a2616142ff00626262190100")
        self.assertEqual(shard_wire.loads(raw), {"a": b"\xff\x00", "bb": 256})
        self.assertEqual(shard_wire.dumps(shard_wire.loads(raw)), raw)

    def test_invalid(self):
        for raw in (b'{}', b'\xa1', b'\x00\x01', b'\xa2aa\x01aa\x02', b'\x81' * 33 + b'\x00'):
            with self.assertRaises(ValueError):
                shard_wire.loads(raw)


if __name__ == "__main__":
    unittest.main()
