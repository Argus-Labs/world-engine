"""Install the World tarball and stage the test game's generated bindings."""
from pathlib import Path
import shutil
import subprocess
import sys

root = Path(__file__).resolve().parent
packer = root.parents[1] / "sdk/unity/pack.py"
archive = root / "Packages/com.arguslabs.world.tgz"
subprocess.run([sys.executable, packer, archive], check=True)

fixtures = root.parent / "conformance/csharp/WorldEngine.World.Samples"
for shard in ("ShatterMark", "Synthetic"):
    target = root / "Assets/World/Shards" / shard
    target.mkdir(parents=True, exist_ok=True)
    shutil.copy(fixtures / shard / "Combat.g.cs", target)
