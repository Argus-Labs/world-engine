"""Build a local UPM tarball without including the Unity project or sample shards."""

import json
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import uuid

root = Path(__file__).resolve().parent
assets = root / "Assets/World"
manifest = json.loads((root / "package.json").read_text())
output = Path(f"{manifest['name']}-{manifest['version']}.tgz")

with tempfile.TemporaryDirectory() as directory:
    package = Path(directory) / "package"
    runtime = package / "Runtime"
    subprocess.run(["dotnet", "build", root / "Sync", f"-p:UnityAssets={runtime}/"], check=True)
    shutil.rmtree(runtime / "Shards")
    # Resolve Newtonsoft through Unity so projects with it installed don't get two assemblies.
    (runtime / "Plugins/Newtonsoft.Json.dll").unlink()
    shutil.copy(root / "package.json", package)
    for name in ("Runtime", "Grpc", "Unity"):
        target = runtime / name
        target.mkdir(exist_ok=True)
        for source in (assets / name).iterdir():
            if source.suffix == ".asmdef":
                # Allow consumers to put generated bindings straight into Assembly-CSharp.
                assembly = json.loads(source.read_text())
                assembly["autoReferenced"] = True
                (target / source.name).write_text(json.dumps(assembly, indent=2))
            elif source.name == "csc.rsp" or (name == "Unity" and source.suffix == ".cs"):
                shutil.copy(source, target)

    # Registry packages are read-only. Unity cannot create missing metadata on import.
    for path in sorted(package.rglob("*")):
        guid = uuid.uuid5(uuid.NAMESPACE_URL, manifest["name"] + "/" + path.relative_to(package).as_posix())
        path.with_name(path.name + ".meta").write_text(f"fileFormatVersion: 2\nguid: {guid.hex}\n")
    with tarfile.open(output, "w:gz") as archive:
        archive.add(package, arcname="package")
print(output)
