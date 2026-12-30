#!/usr/bin/env python3
"""Enforce Go package boundaries from go list's resolved import graph."""
import json
import os
import subprocess
import sys

MODULE = "github.com/lengzhao/GoChainKit/"
PURE = {"common/wirecodec", "common/asset", "common/jsoncodec", "common/statetree"}
LOCAL_HELPERS = {"api/http/ops/resource", "cmd/amountcli"}
# These packages generate runnable devnet configurations and keys. Their exact
# implementation dependencies are composition, never reusable node services.
COMPOSITION = {
    "wallet/account/gateway": {"client/account", "client/gateway", "client/httpapi", "model/account"},
    "wallet/account/keystore": {"model/account"},
    "wallet/account/webauthn": {"client/gateway", "model/account"},
    "node/devnet/utxopow": {"keystore", "keystore/secret", "keystore/ed25519", "network/identity", "protocol/composed/pow"},
    "node/devnet/authority": {"keystore", "keystore/ed25519", "keystore/secret"},
    # Sharded platform composition: node graphs and genesis identities from
    # the manifest, and the shards a running node adopts from the root.
    "shard/accountbatchbft": {"model/system", "protocol/composed/batchbft/timing"},
    "shard/account/sourcequeue": {"model/account", "contract/buildqueue", "contract/settlement"},
    "shard/account": {"contract", "keystore/ed25519", "model/account", "model/system", "protocol/composed", "protocol/composed/poa",
              "storage/journal"},
}
# SDK packages have exact direct dependencies even within their own domain.
CLIENT_IMPORTS = {
    "client/httpapi": set(),
    "client/gateway": {"client/httpapi"},
    "client/utxo": {"client/httpapi"},
    "client/account": {"client/gateway", "common/contractabi", "model/account", "model/system"},
    "wallet/account": {"common/contractabi", "contract/artifact", "model/account", "model/system"},
    "wallet/utxo": {"model/utxo"},
}
# Test fixtures are explicitly named; no general tests/* escape hatch.
FIXTURES = {"tests/signertest", "tests/wiretest", "tests/modeltest", "tests/routertest", "tests/testbackend", "tests/testprotocol"}
FIXTURE_IMPORTS = {
    "tests/routertest": {"network/router"},
    "tests/testbackend": {"storage/backend"},
}


def violation(source, target, test=False):
    wallet = "github.com/lengzhao/WalletKit"
    if target == wallet or target.startswith(wallet + "/"):
        path = target[len(wallet):].lstrip("/")
        if path.startswith(("chains/", "examples/")):
            return True
        if path == "passkey":
            return source not in {"wallet/account/passkey", "wallet/account/webauthn", "examples/passkey"} and not (
                test and source in {"wallet/account", "examples/gck"})
        if path.startswith("passkey/"):
            return True
        if test:
            return False
        if not path:
            return source not in {"wallet/account", "wallet/account/gateway", "wallet/account/keystore",
                                  "wallet/account/passkey", "examples/passkey", "examples/terminal"}
        if source in ("cap/signer", "cap/keystore"):
            return path != source
        if source == "common/signing":
            return path != "signer/domain"
        if path == "signer/raw":
            return source not in ("wallet/utxo", "model/utxo", "protocol/kv", "tests/signertest")
        if source == "model/account":
            return path not in {"keystore/ed25519", "signer/domain", "spc"}
        if source == "wallet/utxo":
            return path != "keystore/ed25519"
        if source == "wallet/account":
            return path not in {"spc", "keystore/ed25519"}
        return not (source.split("/")[0] == "keystore" and path == source)
    if source == "common/contractabi" and not target.startswith(MODULE):
        # Only the value schema and binary codec belong on the ABI boundary.
        return "." in target.split("/")[0] and target not in {"github.com/lengzhao/binary", "github.com/lengzhao/vm/cap/protocol"}
    if not target.startswith(MODULE):
        # Pure helpers cannot acquire third-party implementation dependencies.
        if target == "github.com/fxamacker/cbor/v2":
            return source not in ("common/wirecodec", "tests/wiretest", "wallet/account/webauthn")
        return source in (PURE | LOCAL_HELPERS) and "." in target.split("/")[0]
    target = target[len(MODULE):]
    domain = source.split("/")[0]
    target_domain = target.split("/")[0]
    if source in {"examples/gck", "examples/passkey"} and not test:
        allowed = PURE | {"common/contractabi", "contract/artifact", "model/account", "model/system"}
        return target_domain not in {"core", "cap", "client", "keystore", "wallet"} and target not in allowed
    if source == "common/contractabi":
        return target != "common/wirecodec"
    if not test and target == "common/contractabi":
        return source not in {"model/account", "contract", "wallet/account", "client/account"}
    if target == "common/signing":
        return source not in {"protocol/composed/poa", "protocol/composed/batchbft", "model/system"}
    if source == "common/signing":
        return target not in {"cap/signer", "cap/capability", "core"}
    if domain == "core":
        return True
    if domain == "cap":
        return target_domain not in {"core", "cap"}
    if source in FIXTURES:
        return target_domain not in {"core", "cap"} and target not in PURE and target not in FIXTURE_IMPORTS.get(source, set())
    if source in PURE or source in LOCAL_HELPERS:
        return target_domain not in {"core", "cap"} and target not in PURE
    # Fixtures must never become a bridge for production consumers, including
    # command composition roots. Only actual test files and tests/* can use them.
    if target_domain == "tests":
        return not (test or domain == "tests")
    if not test and target == "api/http/ops/resource":
        return source != "api/http/ops"
    if not test and target.startswith("cmd/gochainkit-shard-test/"):
        return source != "cmd/gochainkit-shard-test"
    if not test and source.startswith(("cmd/gochainkit-shard/", "cmd/gochainkit-shard-test/")):
        root = "cmd/gochainkit-shard/"
        if target.startswith(root):
            shared = {"command", "nodeapi", "workspace", "keys"}
            if source.removeprefix(root) in shared:
                return True
            if source == root + "gateway" and target == root + "keys":
                return True
            return target.removeprefix(root) not in shared
    if not test and domain == "mempool" and target_domain == "mempool":
        return source == "mempool/policy" or target != "mempool/policy"
    if test or domain in {"cmd", "tests"}:
        return False
    if source == "model/system" and target == "model/account":
        return True
    if source == "model/execution" and target in {"model/account", "model/system"}:
        return True
    if target_domain in {"core", "cap"} or target in PURE:
        return False
    if source in CLIENT_IMPORTS:
        return target not in CLIENT_IMPORTS[source]
    if source == "node/devnet":
        return True
    if target in COMPOSITION.get(source, set()):
        return False
    return domain != target_domain or domain == "common"


def check(packages):
    failures = []
    for package in packages:
        name = package["ImportPath"]
        if not name.startswith(MODULE):
            continue
        source = name[len(MODULE):]
        # Presets describe graphs. Only a host may link concrete VM plugins.
        if source == "contract/vmpreset":
            for dep in package.get("Deps", []):
                if dep.startswith("github.com/lengzhao/vm/plugins/"):
                    failures.append(f"{source} -> {dep} (Deps)")
        if source in {"cmd/gochainkit-wallet", "contract/compiler", "contract"}:
            for dep in package.get("Deps", []):
                if source == "contract":
                    forbidden = dep == MODULE + "contract/compiler" or dep.startswith(
                        ("github.com/lengzhao/vm/plugins/builder", "github.com/lengzhao/vm/plugins/compiler",
                         "github.com/lengzhao/vm/plugins/frontend/"))
                else:
                    forbidden = dep in {MODULE + "contract", MODULE + "shard"} or dep.startswith("github.com/tetratelabs/wazero")
                if forbidden:
                    failures.append(f"{source} -> {dep} (Deps)")
        if source in CLIENT_IMPORTS:
            for dep in package.get("Deps", []):
                path = dep.removeprefix(MODULE)
                forbidden = dep == MODULE + "contract" or dep.startswith("github.com/tetratelabs/wazero")
                if dep.startswith(MODULE):
                    domain = path.split("/")[0]
                    forbidden |= domain == "keystore"
                    if source.startswith("wallet/"):
                        forbidden |= domain == "client"
                    elif source != "client/account":
                        forbidden |= domain in {"contract", "model", "wallet"}
                if forbidden or (source.startswith("wallet/") and dep == "net/http"):
                    failures.append(f"{source} -> {dep} (Deps)")
        for field in ("Imports", "TestImports", "XTestImports"):
            for target in package.get(field, []):
                if violation(source, target, field != "Imports"):
                    failures.append(f"{source} -> {target} ({field})")
    return sorted(set(failures))


def main():
    result = subprocess.run([os.environ.get("GO", "go"), "list", "-json", "./..."], capture_output=True, text=True)
    if result.returncode:
        sys.stderr.write(result.stderr)
        return result.returncode
    decoder = json.JSONDecoder()
    data, packages = result.stdout.lstrip(), []
    while data:
        package, end = decoder.raw_decode(data)
        packages.append(package)
        data = data[end:].lstrip()
    failures = check(packages)
    if failures:
        print("Forbidden dependency directions:\n" + "\n".join(failures), file=sys.stderr)
        return 1
    print("Dependency boundaries passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
