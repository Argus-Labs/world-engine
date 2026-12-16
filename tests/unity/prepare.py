"""Install the World tarball and stage the test game's generated bindings."""

import shutil
import subprocess
import sys
from pathlib import Path

root = Path(__file__).resolve().parent
packer = root.parents[1] / "sdk/unity/pack.py"
subprocess.run([sys.executable, packer, "--install", root], check=True)

fixtures = root.parent / "conformance/csharp/WorldEngine.World.Samples"
for shard in ("ShatterMark", "Synthetic"):
    target = root / "Assets/World/Shards" / shard
    target.mkdir(parents=True, exist_ok=True)
    shutil.copy(fixtures / shard / "Combat.g.cs", target)
