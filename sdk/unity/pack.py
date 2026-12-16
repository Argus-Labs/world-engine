"""Build a World Engine UPM archive or install it into a Unity 6 project."""

import argparse
import gzip
import io
import json
import shutil
import subprocess
import tarfile
import tempfile
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parent
PACKAGE = json.loads((ROOT / "package.json").read_bytes())
NAME = PACKAGE["name"]
DEFAULT = f"{NAME}-{PACKAGE['version']}.tgz"
HANDLER = "com.cysharp.yetanotherhttphandler"
PIN = "https://github.com/Cysharp/YetAnotherHttpHandler.git?path=src/YetAnotherHttpHandler#c386c1cc48d2e56711c15286cf2769353fdccf07"


def stage(package: Path):
    runtime = package / "Runtime"
    for folder in ("Runtime", "Editor"):
        shutil.copytree(ROOT / folder, package / folder, ignore=shutil.ignore_patterns("*.meta"))
    shutil.copy(ROOT / "package.json", package)
    for folder, project in (("Core", "WorldEngine.World"), ("Grpc", "WorldEngine.World.Grpc")):
        for source in (ROOT.parent / "csharp/src" / project).glob("*.cs"):
            shutil.copy(source, runtime / folder)
    subprocess.run(["dotnet", "build", ROOT / "Build", f"-p:PluginsDir={runtime / 'Plugins'}"], check=True)

    # Registry packages are read-only. Unity cannot create missing metadata on import.
    for path in sorted(package.rglob("*")):
        guid = uuid.uuid5(uuid.NAMESPACE_URL, NAME + "/" + path.relative_to(package).as_posix())
        path.with_name(path.name + ".meta").write_bytes(f"fileFormatVersion: 2\nguid: {guid.hex}\n".encode())


def normalize(entry: tarfile.TarInfo):
    # Importing the same source twice should leave a clean Git working tree.
    entry.uid = entry.gid = entry.mtime = 0
    entry.uname = entry.gname = ""
    entry.mode = 0o755 if entry.isdir() else 0o644
    return entry


def build(directory: Path) -> bytes:
    package = directory / "package"
    stage(package)
    data = io.BytesIO()
    with (
        gzip.GzipFile(fileobj=data, mode="wb", mtime=0, compresslevel=9) as gz,
        tarfile.open(fileobj=gz, mode="w") as archive,
    ):
        archive.add(package, arcname="package", filter=normalize)
    return data.getvalue()


def install_paths(project: Path):
    manifest = project / "Packages/manifest.json"
    if not manifest.is_file() or not (project / "Assets").is_dir():
        raise ValueError(f"Expected a Unity project with Assets and Packages/manifest.json in {project}")
    settings = json.loads(manifest.read_bytes())
    if not isinstance(settings, dict) or not isinstance(settings.get("dependencies"), dict):
        raise TypeError(f"Missing dependencies object in {manifest}")
    deps = settings["dependencies"]
    if deps.get(HANDLER, PIN) not in (PIN, PACKAGE["dependencies"][HANDLER]):
        raise ValueError(
            f"Existing {HANDLER} pin differs. Keep it and install the standalone archive manually."
        )
    archive = f"{NAME}.tgz"
    if deps.get(NAME) == "file:" + DEFAULT:
        archive = DEFAULT
    if NAME in deps and deps[NAME] != "file:" + archive:
        raise ValueError(
            f"Existing {NAME} dependency has a different source. Remove it first or install manually."
        )
    if NAME not in deps and (manifest.parent / archive).exists():
        raise ValueError(f"Unreferenced {archive} already exists. Move it aside before installing.")
    original = deps.copy()
    deps.setdefault(HANDLER, PIN)
    deps[NAME] = "file:" + archive
    updated = None if deps == original else (json.dumps(settings, indent=2, ensure_ascii=False) + "\n").encode()
    return manifest.parent / archive, manifest, updated


def replace(path: Path, data: bytes):
    if path.exists() and path.read_bytes() == data:
        return
    # Unity should never see a partially written manifest or archive.
    with tempfile.TemporaryDirectory(dir=path.parent) as directory:
        temp = Path(directory) / path.name
        temp.write_bytes(data)
        temp.replace(path)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", nargs="?", type=Path, help=f"Archive path (default {DEFAULT})")
    parser.add_argument("--install", type=Path, metavar="PROJECT", help="Install under PROJECT/Packages")
    args = parser.parse_args()
    if args.install:
        if args.output:
            parser.error("Choose either an output path or --install PROJECT")
        try:
            output, manifest, updated = install_paths(args.install)
        except (ValueError, TypeError) as error:
            parser.error(str(error))
    else:
        output = args.output or Path(DEFAULT)
        updated = None
    with tempfile.TemporaryDirectory() as directory:
        replace(output, build(Path(directory)))
    if updated is not None:
        replace(manifest, updated)
    print(output)


if __name__ == "__main__":
    main()
