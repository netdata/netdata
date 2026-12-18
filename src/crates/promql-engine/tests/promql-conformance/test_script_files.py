# SPDX-License-Identifier: GPL-3.0-or-later
"""A harness file with a command line starts with the Python shebang and is executable; no other file is."""
import os
from pathlib import Path
import re
import unittest

HERE = Path(__file__).resolve().parent
ENTRY = re.compile(r'^if __name__ == "__main__":', re.MULTILINE)


class ScriptFileTests(unittest.TestCase):
    def test_shebang_and_mode_follow_the_command_line_entry(self):
        for path in sorted(HERE.glob("*.py")):
            with self.subTest(file=path.name):
                text = path.read_text()
                runnable = bool(ENTRY.search(text))
                self.assertEqual(text.startswith("#!/usr/bin/env python3\n"), runnable, "shebang")
                self.assertEqual(os.access(path, os.X_OK), runnable, "executable bit")

    def test_test_modules_are_run_by_pytest_only(self):
        for path in sorted([*HERE.glob("test_*.py"), HERE / "conftest.py"]):
            with self.subTest(file=path.name):
                self.assertIsNone(ENTRY.search(path.read_text()))
