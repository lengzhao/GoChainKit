#!/usr/bin/env python3
import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location("guard", Path(__file__).with_name("check-dependencies.py"))
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)

class Boundaries(unittest.TestCase):
    def test_walletkit_direction(self):
        wallet = "github.com/lengzhao/WalletKit/"
        for source in ("cap/signer", "cap/keystore", "keystore/signer"):
            self.assertFalse(guard.violation(source, wallet + source))
        self.assertFalse(guard.violation("wallet/account", wallet + "spc"))
        for source in ("core", "cap/signer", "model/account", "wallet/account"):
            for target in ("passkey", "chains/gochainkit", "examples/gck", "keystore/signer"):
                self.assertTrue(guard.violation(source, wallet + target))

    def test_wallet_adapters(self):
        wk = "github.com/lengzhao/WalletKit"
        self.assertFalse(guard.violation("wallet/account", wk))
        self.assertTrue(guard.violation("model/account", wk))
        self.assertFalse(guard.violation("wallet/account/passkey", wk + "/passkey"))
        self.assertTrue(guard.violation("wallet/account/gateway", wk + "/passkey"))
        self.assertTrue(guard.violation("wallet/account", wk + "/chains/gochainkit", True))

    def test_signing_boundary(self):
        helper = guard.MODULE + "common/signing"
        wallet = "github.com/lengzhao/WalletKit/"
        for source in ("protocol/composed/poa", "protocol/composed/batchbft", "model/system"):
            self.assertFalse(guard.violation(source, helper))
            self.assertTrue(guard.violation(source, wallet + "signer/domain"))
        for source in ("model/utxo", "wallet/utxo", "protocol/kv"):
            self.assertFalse(guard.violation(source, wallet + "signer/raw"))
            self.assertTrue(guard.violation(source, helper))
            self.assertTrue(guard.violation(source, wallet + "signer/domain"))
        self.assertTrue(guard.violation("core", wallet + "signer/raw"))
        for source in ("core", "cap/signer", "client/utxo"):
            self.assertTrue(guard.violation(source, helper))
        self.assertTrue(guard.violation("common/signing", wallet + "chains/gochainkit"))
        self.assertFalse(guard.violation("common/signing", wallet + "signer/domain"))

    def test_c1_timing_direction(self):
        timing = guard.MODULE + "protocol/composed/batchbft/timing"
        self.assertFalse(guard.violation("shard/accountbatchbft", timing))
        self.assertTrue(guard.violation("shard/accountbatchbft", guard.MODULE + "protocol/composed/batchbft"))
        for source in ("shard", "model/system", "cap/shard"):
            self.assertTrue(guard.violation(source, timing))

    def test_account_abi(self):
        for source in ("contract", "model/account", "wallet/account", "client/account"):
            self.assertFalse(guard.violation(source, guard.MODULE + "common/contractabi"))
        for target in ("github.com/tetratelabs/wazero", "github.com/lengzhao/vm/plugins/compiler",
                       guard.MODULE + "contract", guard.MODULE + "model/account"):
            self.assertTrue(guard.violation("common/contractabi", target))
        for source in ("api/http/account", "wallet/account"):
            self.assertTrue(guard.violation(source, guard.MODULE + "model/execution"))
        self.assertTrue(guard.violation("model/account", guard.MODULE + "contract/codec"))

    def test_system_execution_direction(self):
        for source in ("model/account", "model/system"):
            self.assertFalse(guard.violation(source, guard.MODULE + "model/execution"))
            self.assertTrue(guard.violation("model/execution", guard.MODULE + source))
        self.assertTrue(guard.violation("model/system", guard.MODULE + "model/account"))
        self.assertFalse(guard.violation("shard/account", guard.MODULE + "model/system"))
        for target in ("model/system", "model/account", "protocol/composed", "protocol/composed/poa", "replication/neighbor"):
            self.assertTrue(guard.violation("shard", guard.MODULE + target))

    def test_wallet_and_gateway_direction(self):
        self.assertTrue(guard.violation("wallet/account", guard.MODULE + "client/gateway"))
        self.assertFalse(guard.violation("client/account", guard.MODULE + "client/gateway"))
        for source in ("client/gateway", "client/utxo", "client/httpapi"):
            for target in ("client/account", "common/contractabi", "model/account", "model/utxo"):
                self.assertTrue(guard.violation(source, guard.MODULE + target))
        for target in ("wallet/account", "keystore/signer", "wallet/utxo", "storage"):
            self.assertTrue(guard.violation("client/gateway", guard.MODULE + target))
        for source in ("model/account", "model/system", "client/other", "wallet/other"):
            target = "wallet/account" if source.startswith("client/") else "client/gateway"
            self.assertTrue(guard.violation(source, guard.MODULE + target))

    def test_sdk_runtime_dependencies(self):
        for source in guard.CLIENT_IMPORTS:
            pkg = {"ImportPath": guard.MODULE + source, "Deps": [guard.MODULE + "cap/asset"]}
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

    def test_transitive_sdk_isolation(self):
        for source, target in [("client/gateway", guard.MODULE + "model/account"),
                               ("wallet/account", guard.MODULE + "keystore/signer"),
                               ("wallet/utxo", "net/http")]:
            self.assertTrue(guard.check([{"ImportPath": guard.MODULE + source, "Deps": [target]}]))

    def test_devnet_core_has_no_profile_dependencies(self):
        for target in ("keystore", "network/identity", "node/devnet/utxopow", "protocol/composed/pow"):
            self.assertTrue(guard.violation("node/devnet", guard.MODULE + target))

    def test_contract_toolchain_isolation(self):
        for source, target in [("contract", guard.MODULE + "contract/compiler"),
                               ("contract", "github.com/lengzhao/vm/plugins/builder"),
                               ("contract/compiler", "github.com/tetratelabs/wazero"),
                               ("cmd/gochainkit-wallet", guard.MODULE + "shard")]:
            self.assertTrue(guard.check([{"ImportPath": guard.MODULE + source, "Deps": [target]}]))

    def test_shard_commands_compose_only_at_root(self):
        root = "cmd/gochainkit-shard/"
        drill = "cmd/gochainkit-shard-test/"
        self.assertTrue(guard.violation(root[:-1], guard.MODULE + drill + "checks"))
        self.assertTrue(guard.violation(drill + "checks", guard.MODULE + root + "gateway"))
        self.assertFalse(guard.violation(drill[:-1], guard.MODULE + drill + "checks"))
        self.assertFalse(guard.violation(drill + "checks", guard.MODULE + root + "nodeapi"))
        for source, target in [("platform", "audit"),
                               ("nodeapi", "platform"), ("gateway", "keys"), ("workspace", "keys")]:
            self.assertTrue(guard.violation(root + source, guard.MODULE + root + target))
        self.assertFalse(guard.violation(root + "gateway", guard.MODULE + root + "nodeapi"))
        self.assertFalse(guard.violation(root[:-1], guard.MODULE + root + "platform"))

    def test_pool_policy_dependencies(self):
        for source in ("mempool", "mempool/compact"):
            self.assertFalse(guard.violation(source, guard.MODULE + "mempool/policy"))
        self.assertTrue(guard.violation("mempool", guard.MODULE + "mempool/compact"))
        self.assertTrue(guard.violation("mempool/compact", guard.MODULE + "mempool"))

    def test_forbidden(self):
        for source, target in [("core", "cap/model"), ("cap/model", "model/account"), ("storage", "protocol/work"), ("api/http", "model/utxo"), ("api/http/ops/resource", "node")]:
            with self.subTest(source=source, target=target):
                self.assertTrue(guard.violation(source, guard.MODULE + target))
    def test_foundations_have_no_test_bypass(self):
        self.assertTrue(guard.violation("core", guard.MODULE + "cap/model", True))
        self.assertTrue(guard.violation("cap/model", guard.MODULE + "model/account", True))
    def test_allowed(self):
        for source, target in [("storage", "storage/backend"), ("api/http", "cap/model"), ("protocol/kv", "common/statetree"), ("node/devnet/utxopow", "network/identity")]:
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
