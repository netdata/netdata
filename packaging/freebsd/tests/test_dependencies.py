"""Exercise the Poudriere hook using small packages with real checksums."""

import hashlib
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path


HOOK = Path(__file__).resolve().parents[1] / "check-dependencies.sh"


class DependencyTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.hooks = self.root / "hooks"
        self.hooks.mkdir()
        (self.root / "All").mkdir()
        self.queue = self.root / ".poudriere.ports.tobuild"
        self.queue.write_text("net-mgmt/netdata\n")
        self.dep = self.root / "All/pkg-1.pkg"
        self.dep.write_bytes(b"approved")
        digest = hashlib.sha256(self.dep.read_bytes()).hexdigest()
        (self.hooks / "expected.txt").write_text(f"{self.dep.name} {digest}\n")

    def check_hook(self):
        env = dict(os.environ, POUDRIERED=str(self.root), LOG=str(self.root), PACKAGES=str(self.root))
        cmd = ["sh", str(HOOK), "start"]
        if not shutil.which("sha256"):
            # Ubuntu exposes the same hash with a different CLI.
            cmd = ["sh", "-c", 'sha256() { sha256sum "$2" | cut -d" " -f1; }; . "$0"', str(HOOK), "start"]
        return subprocess.run(cmd, env=env, text=True, capture_output=True)

    def test_exact_input(self):
        result = self.check_hook()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.hooks / "selected.txt").read_bytes(), (self.hooks / "expected.txt").read_bytes())

    def test_changed_bytes(self):
        self.dep.write_bytes(b"other")
        result = self.check_hook()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("NETDATA_FREEBSD_DEP +pkg-1.pkg", result.stderr)

    def test_extra_binary(self):
        (self.dep.parent / "another-1.pkg").write_bytes(b"new")
        result = self.check_hook()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("NETDATA_FREEBSD_DEP +another-1.pkg", result.stderr)

    def test_expanded_source_queue(self):
        self.queue.write_text("net-mgmt/netdata\ndevel/other\n")
        result = self.check_hook()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("unexpected source queue", result.stderr)
