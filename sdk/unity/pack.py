"""Build a local UPM tarball without including the Unity project or sample shards."""

import json
import sys
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import uuid

root = Path(__file__).resolve().parent
manifest = json.loads((root / "package.json").read_text())
output = Path(sys.argv[1]) if len(sys.argv) > 1 else Path(f"{manifest['name']}-{manifest['version']}.tgz")

with tempfile.TemporaryDirectory() as directory:
    package = Path(directory) / "package"
    runtime = package / "Runtime"
    # The Unity adapter depends only on the runtime and the transport.
    # The test project installs this archive just like an external game.
    shutil.copytree(root / "Runtime", runtime, ignore=shutil.ignore_patterns("*.meta"))
    shutil.copytree(root / "Editor", package / "Editor", ignore=shutil.ignore_patterns("*.meta"))
    shutil.copy(root / "package.json", package)
    for folder, project in (("Core", "WorldEngine.World"), ("Grpc", "WorldEngine.World.Grpc")):
        for source in (root.parent / "csharp/src" / project).glob("*.cs"):
            shutil.copy(source, runtime / folder)
    subprocess.run(["dotnet", "build", root / "Build", f"-p:PluginsDir={runtime / 'Plugins'}"], check=True)

    # Registry packages are read-only. Unity cannot create missing metadata on import.
    for path in sorted(package.rglob("*")):
        guid = uuid.uuid5(uuid.NAMESPACE_URL, manifest["name"] + "/" + path.relative_to(package).as_posix())
        path.with_name(path.name + ".meta").write_text(f"fileFormatVersion: 2\nguid: {guid.hex}\n")
    with tarfile.open(output, "w:gz") as archive:
        archive.add(package, arcname="package")
print(output)
