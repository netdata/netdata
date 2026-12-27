# SPDX-License-Identifier: GPL-3.0-or-later
"""A harness file with a command line starts with the Python shebang and is executable; no other file is.

Harness modules import each other by bare name from the directories of layout.PYTHON, so a module outside them
cannot be imported, and two modules of one name would hide each other without an error.
"""
from collections import defaultdict
import os
from pathlib import Path
import re
import unittest

import layout

ENTRY = re.compile(r'^if __name__ == "__main__":', re.MULTILINE)
# Directories below the harness that hold no harness module: Go sources, scratch output and caches.
NOT_PYTHON = {layout.ORACLE, layout.GO_CAPTURE}
NOT_PYTHON_NAMES = {".tmp", "__pycache__", ".pytest_cache"}


class ScriptFileTests(unittest.TestCase):
    def test_shebang_and_mode_follow_the_command_line_entry(self):
        for path in layout.python_files():
            with self.subTest(file=path.name):
                text = path.read_text()
                runnable = bool(ENTRY.search(text))
                self.assertEqual(text.startswith("#!/usr/bin/env python3\n"), runnable, "shebang")
                self.assertEqual(os.access(path, os.X_OK), runnable, "executable bit")

    def test_test_modules_are_run_by_pytest_only(self):
        tests = [path for path in layout.python_files() if path.name.startswith("test_")]
        for path in sorted([*tests, layout.ROOT / "conftest.py"]):
            with self.subTest(file=path.name):
                self.assertIsNone(ENTRY.search(path.read_text()))


class ImportDirectoryTests(unittest.TestCase):
    def test_module_names_are_unique_across_the_import_directories(self):
        folders = defaultdict(list)
        for path in layout.python_files():
            folders[path.name].append(path.parent.relative_to(layout.ROOT).as_posix())
        self.assertEqual({name: found for name, found in folders.items() if len(found) > 1}, {})

    def test_every_harness_module_is_in_an_import_directory(self):
        outside = []
        for folder, names, files in os.walk(layout.ROOT):
            folder = Path(folder)
            names[:] = [name for name in names if name not in NOT_PYTHON_NAMES and folder / name not in NOT_PYTHON]
            if folder not in layout.PYTHON:
                outside += [(folder / name).relative_to(layout.ROOT).as_posix() for name in sorted(files)
                            if name.endswith(".py")]
        self.assertEqual(outside, [])
