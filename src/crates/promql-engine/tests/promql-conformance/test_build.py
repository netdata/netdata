# SPDX-License-Identifier: GPL-3.0-or-later
"""How build.py selects and runs tools, and the panic setting that the crate refuses."""
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import build
from build import scratch_root
import layout


class ToolSelection(unittest.TestCase):
    def setUp(self):
        self.task = build.directory(tempfile.mkdtemp(prefix="tool-path-", dir=scratch_root()))
        self.addCleanup(shutil.rmtree, self.task, True)
        # Compilers and rustup shims use their invocation name to select a mode.
        self.alias = self.task / "compiler-alias"
        self.alias.symlink_to(sys.executable)

    def test_empty_path_searches_caller_directory(self):
        self.addCleanup(os.chdir, os.getcwd())
        os.chdir(self.task)
        self.assertEqual(build.tool_path(self.alias.name, {"PATH": ""}), str(self.alias))

    def test_missing_path_uses_system_default(self):
        with patch.dict(os.environ, PATH=str(self.task)):
            with self.assertRaises(FileNotFoundError):
                build.tool_path(self.alias.name, {})

    def test_relative_path_selects_the_same_tool_after_changing_directory(self):
        child = self.task / "child"
        child.mkdir()
        env = dict(os.environ, PATH=os.path.relpath(self.task))
        build.run([self.alias.name, "--version"], child, env)


def test_panic_abort_does_not_compile(toolbox):
    """A panic must be caught before it reaches C, which needs panic=unwind; another setting must not build."""
    toolbox.need("cargo")
    # A target directory of its own neither needs nor disturbs another build.
    env = dict(os.environ, CARGO_TARGET_DIR=str(scratch_root("panic-abort-target")), CARGO_PROFILE_DEV_PANIC="abort")
    done = subprocess.run(["cargo", "check", "--locked", "--lib"], cwd=layout.CRATE, env=env, capture_output=True,
                          text=True, timeout=1800)
    assert done.returncode != 0
    assert "requires panic=unwind" in done.stderr
