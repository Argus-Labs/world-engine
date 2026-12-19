"""Project edits, zero-dependency packaging, and reproducibility of the Unity SDK archive."""

import io
import json
import tarfile
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import pack


class InstallTests(unittest.TestCase):
    def setUp(self):
        root = tempfile.TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.project = Path(root.name) / "Game with spaces"
        (self.project / "Assets").mkdir(parents=True)
        packages = self.project / "Packages"
        packages.mkdir()
        self.manifest = packages / "manifest.json"
        self.archive = packages / f"{pack.NAME}.tgz"
        self.settings = {
            "dependencies": {"com.example.other": "2.0.0"},
            "scopedRegistries": [{"name": "custom"}],
        }
        self.write_manifest()

    def write_manifest(self):
        self.manifest.write_text(json.dumps(self.settings))

    def run_install(self):
        with patch("sys.argv", ["pack.py", "--install", str(self.project)]):
            pack.main()

    def test_second_install_preserves_files_and_manifest_settings(self):
        with patch.object(pack, "build", return_value=b"version 1"):
            self.run_install()
            files = (self.manifest, self.archive)
            before = [p.stat().st_mtime_ns for p in files]
            self.run_install()
            self.assertEqual([p.stat().st_mtime_ns for p in files], before)
        with patch.object(pack, "build", return_value=b"version 2"):
            self.run_install()
        self.assertEqual(self.archive.read_bytes(), b"version 2")
        self.settings["dependencies"][pack.NAME] = "file:" + self.archive.name
        self.assertEqual(json.loads(self.manifest.read_bytes()), self.settings)

    def test_conflicts_leave_project_untouched(self):
        self.settings["dependencies"][pack.NAME] = "custom"
        self.write_manifest()
        with self.assertRaises(ValueError):
            pack.install_paths(self.project)
        self.assertEqual(json.loads(self.manifest.read_bytes()), self.settings)
        self.assertFalse(self.archive.exists())

    def test_failed_build_does_not_publish_a_new_manifest(self):
        with patch.object(pack, "build", side_effect=RuntimeError), self.assertRaises(RuntimeError):
            self.run_install()
        self.assertEqual(json.loads(self.manifest.read_bytes()), self.settings)
        self.assertFalse(self.archive.exists())

    def test_archive_ignores_machine_paths_timestamps_and_modes(self):
        def stage(package):
            package.mkdir()
            source = package / "Example.cs"
            source.write_bytes(b"example")
            source.chmod(0o755 if package.parent.name == "a" else 0o644)

        with patch.object(pack, "stage", side_effect=stage):
            a, b = self.project / "a", self.project / "b"
            a.mkdir()
            b.mkdir()
            self.assertEqual(pack.build(a), pack.build(b))

    def test_real_stage_builds_zero_dll_slim_v4_archive(self):
        a, b = self.project / "build_a", self.project / "build_b"
        a.mkdir()
        b.mkdir()
        raw_a = pack.build(a)
        raw_b = pack.build(b)
        self.assertEqual(raw_a, raw_b, "real UPM archive must be byte-for-byte deterministic")

        with tarfile.open(fileobj=io.BytesIO(raw_a), mode="r:gz") as archive:
            names = set(archive.getnames())
            jslib_meta = archive.extractfile(
                "package/Runtime/Unity/Plugins/WebGL/WorldWebSocket.jslib.meta"
            )
            self.assertIsNotNone(jslib_meta)
            meta_text = jslib_meta.read().decode()
            self.assertIn("PluginImporter:", meta_text)
            self.assertIn("WebGL: WebGL", meta_text)

        self.assertIn("package/package.json", names)
        self.assertIn("package/Runtime/Core/MsgPackReader.cs", names)
        self.assertIn("package/Runtime/Core/MsgPackWriter.cs", names)
        self.assertIn("package/Runtime/Core/ShardSession.cs", names)
        self.assertIn("package/Runtime/Core/Transport.cs", names)
        self.assertIn("package/Runtime/Unity/WorldRunner.cs", names)
        self.assertIn("package/Runtime/Unity/EntityViews.cs", names)
        self.assertIn("package/Runtime/Unity/UnityWebSocketTransport.cs", names)
        self.assertIn("package/Runtime/Unity/Plugins/WebGL/WorldWebSocket.jslib", names)
        self.assertIn("package/Editor/WorldRunnerEditor.cs", names)

        self.assertFalse(any(name.endswith(".dll") for name in names), "Slim v4 UPM package must pack zero DLLs")
        self.assertFalse(any("Grpc" in name for name in names), "Slim v4 UPM package must contain no gRPC files")
