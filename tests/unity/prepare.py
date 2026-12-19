"""Install the Slim v4 World Unity tarball and generate conformance bindings."""

import subprocess
import sys
from pathlib import Path

root = Path(__file__).resolve().parent
repo = root.parents[1]
packer = repo / "sdk/unity/pack.py"
subprocess.run([sys.executable, packer, "--install", root], check=True)

target = root / "Assets/World/Shards/Sample"
target.mkdir(parents=True, exist_ok=True)
subprocess.run(
    [
        "go",
        "run",
        "./cli/cmd/world",
        "gen",
        "--pkg",
        "./tests/conformance/cmd/livehost",
        "--cs",
        str(target / "Sample.g.cs"),
        "--cs-namespace",
        "Conformance",
        "--cs-class",
        "Sample",
    ],
    cwd=repo,
    check=True,
)
