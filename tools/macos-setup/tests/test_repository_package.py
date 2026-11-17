"""Exercise repository packaging with local Git objects and disposable outputs only."""
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest

REPO = Path(__file__).resolve().parents[3]
SETUP = REPO / "tools/macos-setup"
PACKAGER = REPO / "scripts/package-macos-setup.py"


class RepositoryPackageTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.fixture = tempfile.TemporaryDirectory()
        cls.repo = Path(cls.fixture.name).resolve() / "repo"
        subprocess.run(["git", "clone", "--quiet", "--no-hardlinks", "--no-checkout", str(REPO), str(cls.repo)], check=True)
        cls.commit = subprocess.check_output(["git", "-C", str(cls.repo), "rev-parse", "HEAD"], text=True).strip()
        cls.go_mod = subprocess.check_output(["git", "-C", str(cls.repo), "show", "HEAD:go.mod"])

    @classmethod
    def tearDownClass(cls):
        cls.fixture.cleanup()

    def setUp(self):
        # Missing packaging is the intended initial RED, not an import crash.
        self.assertTrue(PACKAGER.is_file(), "repository packaging entry point is missing")
        spec = importlib.util.spec_from_file_location("package_macos_setup", PACKAGER)
        self.module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.module)
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        self.setup = self.root / "setup"
        shutil.copytree(SETUP, self.setup, ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))
        self.output = self.root / "output"

    def build(self, ref="HEAD"):
        return self.module.build_package(self.repo, self.setup, self.output, ref)

    def test_package_contains_committed_gateway_and_allowlisted_setup(self):
        package = self.build()
        self.assertEqual((package / "payload/gateway/go.mod").read_bytes(), self.go_mod)
        provenance = json.loads((package / "SOURCE-PROVENANCE.json").read_text())
        self.assertEqual(provenance["gateway_commit"], self.commit)
        for name in (".claude-plugin/plugin.json", "hooks/hooks.json", "hooks/register.ts", "hooks/policy.ts", "hooks/commands.ts", "types/index.d.ts"):
            self.assertTrue((package / "payload/agent-model-router" / name).is_file(), name)
        self.assertFalse((package / "payload/gateway/tools/macos-setup").exists())
        self.assertFalse((package / "payload/gateway/.git").exists())
        omitted = "docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md"
        self.assertFalse((package / "payload/gateway" / omitted).exists())
        self.assertTrue(any(row["path"] == omitted for row in provenance["gateway_exclusions"]))

    def test_package_omits_untracked_files(self):
        sentinel = self.repo / "untracked-operator-notes.txt"
        sentinel.write_text("not part of the committed source\n")
        self.addCleanup(sentinel.unlink)
        (self.setup / "operator-notes.txt").write_text("not allowlisted\n")
        package = self.build()
        self.assertFalse((package / "payload/gateway/untracked-operator-notes.txt").exists())
        self.assertFalse((package / "operator-notes.txt").exists())

    def test_existing_output_is_untouched(self):
        self.output.mkdir()
        sentinel = self.output / "keep.txt"
        sentinel.write_bytes(b"keep these bytes")
        with self.assertRaises((ValueError, FileExistsError)):
            self.build()
        self.assertEqual(sentinel.read_bytes(), b"keep these bytes")
        self.assertEqual(list(self.output.iterdir()), [sentinel])

    def test_package_rejects_symlink_input(self):
        target = self.setup / "setup.sh"
        target.unlink()
        target.symlink_to(SETUP / "setup.sh")
        with self.assertRaises(ValueError):
            self.build()
        self.assertFalse((self.output / "codex-gateway-mac-setup.tar.gz").exists())

    def test_package_rejects_symlink_parent_input(self):
        lib = self.setup / "lib"
        shutil.rmtree(lib)
        lib.symlink_to(SETUP / "lib", target_is_directory=True)
        with self.assertRaises(ValueError):
            self.build()
        self.assertFalse((self.output / "codex-gateway-mac-setup.tar.gz").exists())

    def test_package_rejects_symlink_ancestor_input(self):
        outside_tools = self.root / "outside-tools"
        outside_tools.mkdir()
        self.setup.rename(outside_tools / "macos-setup")
        linked_tools = self.root / "tools"
        linked_tools.symlink_to(outside_tools, target_is_directory=True)
        self.setup = linked_tools / "macos-setup"
        with self.assertRaises(ValueError):
            self.build()
        self.assertFalse(self.output.exists())

    def test_invalid_ref_creates_no_output(self):
        with self.assertRaises(ValueError):
            self.build("--all")
        self.assertFalse(self.output.exists())

    def test_manifest_and_archive_match(self):
        package = self.build()
        manifest = json.loads((package / "manifest.json").read_text())
        actual = {p.relative_to(package).as_posix(): hashlib.sha256(p.read_bytes()).hexdigest()
                  for p in package.rglob("*") if p.is_file() and p != package / "manifest.json"}
        self.assertEqual(manifest, {"format": 1, "files": actual})
        archive = self.output / "codex-gateway-mac-setup.tar.gz"
        sidecar = self.output / "codex-gateway-mac-setup.tar.gz.sha256"
        self.assertEqual(sidecar.read_text(), hashlib.sha256(archive.read_bytes()).hexdigest() + "  " + archive.name + "\n")
        with tarfile.open(archive) as tar:
            for member in tar.getmembers():
                self.assertTrue(member.isfile() or member.isdir(), member.name)
                self.assertFalse(member.name.startswith("/"), member.name)
                self.assertNotIn("..", Path(member.name).parts)
                self.assertEqual((member.uid, member.gid, member.uname, member.gname), (0, 0, "", ""))
                if member.isfile():
                    relative = Path(member.name).relative_to("codex-gateway-mac-setup")
                    self.assertEqual(tar.extractfile(member).read(), (package / relative).read_bytes())

    def test_cli_outputs_a_usable_package_without_installing(self):
        result = subprocess.run([os.sys.executable, str(PACKAGER), "--output", str(self.output), "--ref", self.commit], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        package = self.output / "codex-gateway-mac-setup"
        check = subprocess.run(["/bin/bash", str(package / "setup.sh"), "--help"], capture_output=True, text=True)
        self.assertEqual(check.returncode, 0, check.stderr)
        self.assertIn("--rollback-settings", check.stdout)


if __name__ == "__main__":
    unittest.main()
