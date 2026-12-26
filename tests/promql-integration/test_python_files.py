# SPDX-License-Identifier: GPL-3.0-or-later
"""A file with a command line starts with the Python shebang and is executable; no other file is.

The modules of this directory import each other by bare name from the directories of places.PYTHON, and the
Grafana tests also put the conformance harness's module directories on sys.path in the same process. Two modules
of one name would hide each other without an error.
"""
from collections import defaultdict
import importlib.util
import os
from pathlib import Path
import re
import unittest

import places

ENTRY = re.compile(r"""^if __name__ == ["']__main__["']:""", re.MULTILINE)
NOT_PYTHON_NAMES = {".tmp", "__pycache__", ".pytest_cache"}


def harness_layout():
    """The conformance harness's layout module, loaded under another name so that nothing else sees it."""
    spec = importlib.util.spec_from_file_location("harness_layout", places.HARNESS / "layout.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class ScriptFileTests(unittest.TestCase):
    def test_shebang_and_mode_follow_the_command_line_entry(self):
        for path in places.python_files():
            with self.subTest(file=path.relative_to(places.ROOT).as_posix()):
                text = path.read_text()
                runnable = bool(ENTRY.search(text))
                self.assertEqual(text.startswith("#!/usr/bin/env python3\n"), runnable, "shebang")
                self.assertEqual(os.access(path, os.X_OK), runnable, "executable bit")

    def test_test_modules_are_run_by_pytest_only(self):
        tests = [path for path in places.python_files() if path.name.startswith("test_")]
        for path in sorted([*tests, places.ROOT / "conftest.py"]):
            with self.subTest(file=path.relative_to(places.ROOT).as_posix()):
                self.assertIsNone(ENTRY.search(path.read_text()))


class ImportDirectoryTests(unittest.TestCase):
    def test_module_names_are_unique_here_and_across_the_harness(self):
        folders = defaultdict(list)
        for path in places.python_files():
            folders[path.name].append(path.parent.relative_to(places.REPOSITORY).as_posix())
        for path in harness_layout().python_files():
            if path.name != "conftest.py":  # pytest imports each conftest.py by its own path
                folders[path.name].append(path.parent.relative_to(places.REPOSITORY).as_posix())
        self.assertEqual({name: found for name, found in folders.items() if len(found) > 1}, {})

    def test_every_module_is_in_an_import_directory(self):
        outside = []
        for folder, names, files in os.walk(places.ROOT):
            folder = Path(folder)
            names[:] = [name for name in names if name not in NOT_PYTHON_NAMES]
            if folder not in places.PYTHON:
                outside += [(folder / name).relative_to(places.ROOT).as_posix() for name in sorted(files)
                            if name.endswith(".py")]
        self.assertEqual(outside, [])
