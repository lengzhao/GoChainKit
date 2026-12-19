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
    "node/devnet": {"keystore", "model/utxo/wallet", "network/identity", "protocol/composed/pow"},
    "node/devnet/authority": {"keystore", "keystore/ed25519", "keystore/secret"},
    # Sharded platform composition: node graphs and genesis identities from
    # the manifest, and the shards a running node adopts from the root.
    "shard": {"contract", "keystore/ed25519", "model/account", "model/system", "protocol/composed", "protocol/composed/poa",
              "replication/neighbor", "storage/journal"},
}
# Client-side composition uses the wire codecs and signing implementation.
# The HTTP client must remain independent of key storage and the wallet.
CLIENT_IMPORTS = {
    "client/gateway": {"contract/codec", "model/account", "model/system"},
    "wallet/account": {"client/gateway", "contract/codec", "contract/artifact", "keystore/signer", "model/account", "model/system"},
}
# Test fixtures are explicitly named; no general tests/* escape hatch.
FIXTURES = {"tests/wiretest", "tests/modeltest", "tests/routertest", "tests/testbackend", "tests/testprotocol"}
FIXTURE_IMPORTS = {
    "tests/routertest": {"network/router"},
    "tests/testbackend": {"storage/backend"},
}


def violation(source, target, test=False):
    if not target.startswith(MODULE):
        # Pure helpers cannot acquire third-party implementation dependencies.
        if target == "github.com/fxamacker/cbor/v2":
            return source not in ("common/wirecodec", "tests/wiretest")
        return source in (PURE | LOCAL_HELPERS) and "." in target.split("/")[0]
    target = target[len(MODULE):]
    domain = source.split("/")[0]
    target_domain = target.split("/")[0]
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
    if test or domain in {"cmd", "tests"}:
        return False
    if source == "model/system" and target == "model/account":
        return True
    if source == "model/execution" and target in {"model/account", "model/system"}:
        return True
    if target_domain in {"core", "cap"} or target in PURE:
        return False
    if target in COMPOSITION.get(source, set()) or target in CLIENT_IMPORTS.get(source, set()):
        return False
    return domain != target_domain or domain == "common"


def check(packages):
    failures = []
    for package in packages:
        name = package["ImportPath"]
        if not name.startswith(MODULE):
            continue
        source = name[len(MODULE):]
        if source in CLIENT_IMPORTS:
            for dep in package.get("Deps", []):
                if dep == MODULE + "contract" or dep.startswith("github.com/tetratelabs/wazero"):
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
