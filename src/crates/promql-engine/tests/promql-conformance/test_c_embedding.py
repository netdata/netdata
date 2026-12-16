#!/usr/bin/env python3
"""Exercise tool selection and the complete instant-set caller records."""
import copy
import json
import os
import sys
import tempfile
import unittest
from unittest.mock import patch

import build
import c_embedding


def witnesses():
    rows = []
    for page in (1, 17, 1024):
        for kind in range(3):
            for arm in range(6):
                rows.append({
                    "instant_set_case": "pass", "page": page, "request_kind": kind,
                    "delayed": 0, "arm": arm, "status": (0, 5, 5, 3, 6, 6)[arm],
                    "chunks": (4, 0, 0, 1, 1, 4)[arm], "commit_attempts": int(arm in (0, 5)),
                    "failed_series": 1 if arm == 1 else 4 if arm == 2 else 0,
                    "fetched": 100, "work": 1000,
                })
    rows.append({"instant_set_replay": "pass", "cases": 54, "page_sizes": 3, "request_kinds": 3})
    return rows


class ToolSelection(unittest.TestCase):
    def setUp(self):
        scratch = c_embedding.HERE / ".tmp"
        scratch.mkdir(exist_ok=True)
        self.task = build.directory(tempfile.mkdtemp(prefix="tool-path-", dir=build.directory(scratch)))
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
        args = [self.alias.name, "--version"]
        with self.subTest("embedding"):
            result = c_embedding.command(self.task, "probe", args, child, env)
            self.assertEqual(os.path.basename(result.args[0]), self.alias.name)
            self.assertTrue(os.path.samefile(result.args[0], self.alias))
        with self.subTest("build"):
            build.run(args, child, env)


class CallerRecords(unittest.TestCase):
    def test_complete_set_panel(self):
        rows = witnesses()
        self.assertEqual(c_embedding.instant_set_records("complete", rows), rows)

    def test_missing_duplicate_reordered_and_unknown_records(self):
        rows = witnesses()
        cases = {
            "missing": rows[:17] + rows[18:],
            "duplicate": rows[:17] + [rows[16]] + rows[18:],
            "reordered": [rows[1], rows[0], *rows[2:]],
            "extra": [*rows[:-1], rows[0], rows[-1]],
            "summary": [*rows[:-1], {"instant_set_replay": "pass"}],
        }
        for name, case in cases.items():
            with self.subTest(name=name), self.assertRaises(ValueError):
                c_embedding.instant_set_records(name, case)

    def test_invalid_fields_and_failure_phases(self):
        changes = {
            "status": (1, "status", 0), "chunks": (4, "chunks", 4),
            "delayed": (0, "delayed", 1), "first": (0, "commit_attempts", 4),
            "later_first": (3, "commit_attempts", 92),
            "failed": (2, "failed_series", 90), "success_failed": (0, "failed_series", 1),
            "negative": (0, "work", -1), "boolean": (0, "arm", False),
            "unknown": (0, "unexpected", 0), "marker": (0, "instant_set_case", "failed"),
        }
        for name, (index, field, value) in changes.items():
            rows = copy.deepcopy(witnesses())
            rows[index][field] = value
            with self.subTest(name=name), self.assertRaises(ValueError):
                c_embedding.instant_set_records(name, rows)

    def test_legacy_roster_without_set_panel_is_rejected(self):
        # Even otherwise valid historical records cannot substitute for the current panel.
        with self.assertRaises(ValueError):
            c_embedding.native_records("missing-set", b"\n".join(json.dumps({}).encode() for _ in range(48)))


if __name__ == "__main__":
    unittest.main()
