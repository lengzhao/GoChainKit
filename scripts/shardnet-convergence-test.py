#!/usr/bin/env python3
"""Offline tests of shardnet-convergence.py against simulated replica APIs."""
import contextlib
import io
from pathlib import Path
import runpy
import unittest

A, B, C, D = "aa" * 32, "bb" * 32, "cc" * 32, "dd" * 32


def network(*apis):
    nodes = [{"member": f"s1-v{i:02d}", "verify": "full", "api": a} for i, a in enumerate(apis)]
    return {"shards": [{"id": 1, "nodes": nodes}]}


def load(heads, chains):
    """heads: api -> list of (head, finalized, ID) per sample (last repeats);
    chains: api -> {height: canonical ID}."""
    mod = runpy.run_path(str(Path(__file__).with_name("shardnet-convergence.py")))
    calls = {a: 0 for a in heads}

    def head(api):
        i = calls[api]
        calls[api] += 1
        seq = heads[api]
        return seq[min(i, len(seq) - 1)]

    def get(url):
        api, _, path = url.partition("/v1/shards/1/heights/")
        block = chains[api].get(int(path))
        return {"ids": [block] if block else []}

    mod["check"].__globals__.update(head=head, get=get)
    return mod["check"]


class Convergence(unittest.TestCase):
    def run_check(self, heads, chains, timeout=60):
        check = load(heads, chains)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            check(network(*heads), timeout, interval=0)
        return out.getvalue()

    def test_final_read_must_still_match_checkpoint(self):
        class ChangedChain(dict):
            def get(self, height):
                block = super().get(height)
                if height == 11:
                    self[height] = C
                return block

        heads = {u: [(10, 8, A), (13, 11, B)] for u in ("a", "b")}
        with self.assertRaisesRegex(ValueError, "target checkpoint"):
            self.run_check(heads, {u: ChangedChain({8: A, 11: B}) for u in heads})

    def test_agreeing_replicas_pass(self):
        chain = {8: A, 11: B, 12: D}
        out = self.run_check({"a": [(10, 8, A), (13, 11, B)], "b": [(10, 8, A), (13, 11, B)]},
                             {"a": chain, "b": chain})
        self.assertIn(f"2 replicas agree at finalized height 11: {B} (2 common checkpoints verified)", out)

    def test_new_checkpoint_not_canonical_rejected(self):
        # Owner's 878401a counterexample: b reports (11, cc) but its own
        # canonical block at 11 is bb. The old script accepted it.
        chain = {8: A, 11: B}
        with self.assertRaisesRegex(ValueError, "shard 1: b finalized cc+ at height 11, a finalized bb+"):
            self.run_check({"a": [(10, 8, A), (13, 11, B)], "b": [(10, 8, A), (13, 11, C)]},
                           {"a": chain, "b": chain})

    def test_checkpoint_conflicting_with_own_chain_rejected(self):
        # Only b finalizes 12; its checkpoint is not its canonical block.
        chain = {8: A, 11: B, 12: D}
        with self.assertRaisesRegex(ValueError, "b: canonical dd+ at finalized height 12, checkpoint cc+"):
            self.run_check({"a": [(10, 8, A), (13, 11, B)], "b": [(10, 8, A), (13, 12, C)]},
                           {"a": chain, "b": chain})

    def test_same_height_conflict_across_replicas_rejected(self):
        with self.assertRaisesRegex(ValueError, "shard 1: b finalized dd+ at height 8"):
            self.run_check({"a": [(10, 8, A)], "b": [(10, 8, D)]}, {"a": {8: A}, "b": {8: D}})

    def test_replica_changes_checkpoint_rejected(self):
        with self.assertRaisesRegex(ValueError, "a: finalized aa+ then bb+ at height 8"):
            self.run_check({"a": [(10, 8, A), (11, 8, B)], "b": [(10, 8, A), (11, 8, A)]},
                           {"a": {8: A}, "b": {8: A}})

    def test_finality_regression_rejected(self):
        with self.assertRaisesRegex(ValueError, "a: finality moved back from 8 to 7"):
            self.run_check({"a": [(10, 8, A), (11, 7, D)], "b": [(10, 8, A), (11, 8, A)]},
                           {"a": {7: D, 8: A}, "b": {8: A}})

    def test_lost_initial_checkpoint_rejected(self):
        with self.assertRaisesRegex(ValueError, "b: canonical dd+ at finalized height 8"):
            self.run_check({"a": [(10, 8, A), (13, 11, B)], "b": [(10, 8, A), (13, 11, B)]},
                           {"a": {8: A, 11: B}, "b": {8: D, 11: B}})

    def test_stall_times_out(self):
        with self.assertRaisesRegex(TimeoutError, "finality stalled"):
            self.run_check({"a": [(10, 8, A)], "b": [(10, 8, A)]}, {"a": {8: A}, "b": {8: A}}, timeout=0)


if __name__ == "__main__":
    unittest.main()
