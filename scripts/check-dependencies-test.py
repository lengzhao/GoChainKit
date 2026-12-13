#!/usr/bin/env python3
import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location("guard", Path(__file__).with_name("check-dependencies.py"))
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)

class Boundaries(unittest.TestCase):
    def test_forbidden(self):
        for source, target in [("core", "cap/model"), ("cap/model", "model/account"), ("storage", "protocol/work"), ("api/http", "model/utxo"), ("internal/resource", "node")]:
            with self.subTest(source=source, target=target):
                self.assertTrue(guard.violation(source, guard.MODULE + target))
    def test_foundations_have_no_test_bypass(self):
        self.assertTrue(guard.violation("core", guard.MODULE + "cap/model", True))
        self.assertTrue(guard.violation("cap/model", guard.MODULE + "model/account", True))
    def test_allowed(self):
        for source, target in [("storage", "storage/backend"), ("api/http", "cap/model"), ("protocol/kv", "internal/statetree"), ("node/devnet", "model/utxo/wallet")]:
            self.assertFalse(guard.violation(source, guard.MODULE + target))
    def test_composition_does_not_cover_new_edges(self):
        self.assertTrue(guard.violation("node/devnet", guard.MODULE + "storage"))
        self.assertTrue(guard.violation("node/devnet/authority/other", guard.MODULE + "keystore"))
    def test_fixtures_cannot_bridge_production(self):
        for source in ("storage", "node", "cmd/gochainkit"):
            self.assertTrue(guard.violation(source, guard.MODULE + "internal/testbackend"))
        self.assertFalse(guard.violation("storage", guard.MODULE + "internal/testbackend", True))
        self.assertFalse(guard.violation("tests/integration", guard.MODULE + "internal/testbackend"))
        self.assertFalse(guard.violation("internal/testbackend", guard.MODULE + "storage/backend"))
        self.assertTrue(guard.violation("internal/testbackend", guard.MODULE + "protocol/work"))
    def test_test_import_classification(self):
        package = {"ImportPath": guard.MODULE + "storage", "Imports": [guard.MODULE + "protocol/work"], "TestImports": [guard.MODULE + "protocol/kv"], "XTestImports": [guard.MODULE + "protocol/powkv"]}
        self.assertEqual(guard.check([package]), ["storage -> " + guard.MODULE + "protocol/work (Imports)"])
    def test_pure_helper_rejects_external_dependency(self):
        self.assertTrue(guard.violation("internal/resource", "github.com/example/implementation"))

if __name__ == "__main__":
    unittest.main()
