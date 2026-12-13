#!/usr/bin/env python3
"""Prove make ci rejects real forbidden production and test imports early."""
from pathlib import Path
import subprocess
import tempfile

root = Path(__file__).resolve().parent.parent
for suffix, field in ((".go", "Imports"), ("_test.go", "TestImports")):
    with tempfile.NamedTemporaryFile(mode="w", prefix="gck23_dependency_", suffix=suffix, dir=root / "core", delete=False) as source:
        source.write('package core\nimport _ "github.com/lengzhao/GoChainKit/cap/observe"\n')
        path = Path(source.name)
    try:
        result = subprocess.run(["make", "ci"], cwd=root, capture_output=True, text=True)
        output = result.stdout + result.stderr
        expected = f"core -> github.com/lengzhao/GoChainKit/cap/observe ({field})"
        if result.returncode == 0 or expected not in output:
            raise SystemExit("make ci failed to reject injected source:\n" + output)
        print(f"Injected forbidden {field} rejected by make ci")
    finally:
        path.unlink()
