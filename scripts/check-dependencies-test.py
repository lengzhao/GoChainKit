#!/usr/bin/env python3
import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location("guard", Path(__file__).with_name("check-dependencies.py"))
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)

class Boundaries(unittest.TestCase):
    def test_system_execution_direction(self):
        for source in ("model/account", "model/system"):
            self.assertFalse(guard.violation(source, guard.MODULE + "model/execution"))
            self.assertTrue(guard.violation("model/execution", guard.MODULE + source))
        self.assertTrue(guard.violation("model/system", guard.MODULE + "model/account"))
        self.assertFalse(guard.violation("shard/accountpoa", guard.MODULE + "model/system"))
        for target in ("model/system", "model/account", "protocol/composed", "protocol/composed/poa", "replication/neighbor"):
            self.assertTrue(guard.violation("shard", guard.MODULE + target))

    def test_wallet_and_gateway_direction(self):
        self.assertFalse(guard.violation("wallet/account", guard.MODULE + "client/gateway"))
        for target in ("wallet/account", "keystore/signer", "model/utxo/wallet", "storage"):
            self.assertTrue(guard.violation("client/gateway", guard.MODULE + target))
        for source in ("model/account", "model/system", "client/other", "wallet/other"):
            target = "wallet/account" if source.startswith("client/") else "client/gateway"
            self.assertTrue(guard.violation(source, guard.MODULE + target))

    def test_sdk_runtime_dependencies(self):
        for source in ("client/gateway", "wallet/account"):
            pkg = {"ImportPath": guard.MODULE + source, "Deps": [guard.MODULE + "contract/codec"]}
            self.assertEqual(guard.check([pkg]), [])
            pkg["Deps"] += [guard.MODULE + "contract", "github.com/tetratelabs/wazero"]
            self.assertEqual(len(guard.check([pkg])), 2)

    def test_plugin_helpers_and_shared_packages(self):
        for source, target in [("api/http/ops", "api/http/ops/resource"),
                               ("cmd/gochainkit-wallet", "cmd/amountcli"),
                               ("client/gateway", "cap/query/transferapi")]:
            self.assertFalse(guard.violation(source, guard.MODULE + target))
        for source, target in [("api/http/utxo", "api/http/ops/resource"),
                               ("common/asset", "model/utxo"),
                               ("storage", "common/unlisted"),
                               ("cmd/gochainkit", "tests/wiretest"),
                               ("tests/wiretest", "storage")]:
            self.assertTrue(guard.violation(source, guard.MODULE + target))

    def test_forbidden(self):
        for source, target in [("core", "cap/model"), ("cap/model", "model/account"), ("storage", "protocol/work"), ("api/http", "model/utxo"), ("api/http/ops/resource", "node")]:
            with self.subTest(source=source, target=target):
                self.assertTrue(guard.violation(source, guard.MODULE + target))
    def test_foundations_have_no_test_bypass(self):
        self.assertTrue(guard.violation("core", guard.MODULE + "cap/model", True))
        self.assertTrue(guard.violation("cap/model", guard.MODULE + "model/account", True))
    def test_allowed(self):
        for source, target in [("storage", "storage/backend"), ("api/http", "cap/model"), ("protocol/kv", "common/statetree"), ("node/devnet", "model/utxo/wallet")]:
            self.assertFalse(guard.violation(source, guard.MODULE + target))
    def test_composition_does_not_cover_new_edges(self):
        self.assertTrue(guard.violation("node/devnet", guard.MODULE + "storage"))
        self.assertTrue(guard.violation("node/devnet/authority/other", guard.MODULE + "keystore"))
    def test_fixtures_cannot_bridge_production(self):
        for source in ("storage", "node", "cmd/gochainkit"):
            self.assertTrue(guard.violation(source, guard.MODULE + "tests/testbackend"))
        self.assertFalse(guard.violation("storage", guard.MODULE + "tests/testbackend", True))
        self.assertFalse(guard.violation("tests/integration", guard.MODULE + "tests/testbackend"))
        self.assertFalse(guard.violation("tests/testbackend", guard.MODULE + "storage/backend"))
        self.assertTrue(guard.violation("tests/testbackend", guard.MODULE + "protocol/work"))
    def test_test_import_classification(self):
        package = {"ImportPath": guard.MODULE + "storage", "Imports": [guard.MODULE + "protocol/work"], "TestImports": [guard.MODULE + "protocol/kv"], "XTestImports": [guard.MODULE + "protocol/powkv"]}
        self.assertEqual(guard.check([package]), ["storage -> " + guard.MODULE + "protocol/work (Imports)"])
    def test_pure_helper_rejects_external_dependency(self):
        self.assertTrue(guard.violation("api/http/ops/resource", "github.com/example/implementation"))

if __name__ == "__main__":
    unittest.main()
