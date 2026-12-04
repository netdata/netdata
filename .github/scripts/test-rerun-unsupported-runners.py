#!/usr/bin/env python3

import importlib.util
from pathlib import Path
import re
import unittest
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location("rerun", Path(__file__).with_name("rerun-unsupported-runners.py"))
rerun = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(rerun)

ROOT = Path(__file__).resolve().parents[2]
WORKFLOWS = ROOT / ".github" / "workflows"
REPO = "netdata/netdata"
UNSUPPORTED = "Build Static (armv7l, false, ubuntu-24.04-arm)"
OTHER = "Build Static (x86_64, false, ubuntu-latest)"
CONSEQUENCE = "Test Consolidated Artifacts (Source)"


def run_record(**changes):
    run = {"id": 7, "name": "Build", "status": "completed", "conclusion": "failure", "run_attempt": 1,
           "workflow_id": 3, "event": "pull_request", "head_branch": "fix", "head_repository": {"full_name": "a/b"}}
    run.update(changes)
    return run


def workflow_names():
    return {re.sub(r"^name:\s*", "", line).strip() for path in WORKFLOWS.glob("*.yml")
            for line in path.read_text(encoding="utf-8").splitlines() if line.startswith("name:")}


class DecideTest(unittest.TestCase):
    def test_decisions(self):
        cases = {
            "only unsupported runners": (run_record(), 7, {UNSUPPORTED: True}, True),
            "unsupported runner with its consequence job": (run_record(), 7, {UNSUPPORTED: True, CONSEQUENCE: False},
                                                            True),
            "unsupported runner with another failure": (run_record(), 7, {UNSUPPORTED: True, OTHER: False}, False),
            "only other failures": (run_record(), 7, {OTHER: False}, False),
            "only the consequence job": (run_record(), 7, {CONSEQUENCE: False}, False),
            "no failed jobs": (run_record(), 7, {}, False),
            "attempt below the limit": (run_record(run_attempt=rerun.MAX_ATTEMPTS - 1), 7, {UNSUPPORTED: True}, True),
            "last attempt": (run_record(run_attempt=rerun.MAX_ATTEMPTS), 7, {UNSUPPORTED: True}, False),
            "newer run exists": (run_record(), 8, {UNSUPPORTED: True}, False),
            "run not listed": (run_record(), None, {UNSUPPORTED: True}, False),
            "run still in progress": (run_record(status="in_progress", conclusion=None), 7, {UNSUPPORTED: True},
                                      False),
            "cancelled run": (run_record(conclusion="cancelled"), 7, {UNSUPPORTED: True}, False),
        }
        for name, (run, newest, failures, expected) in cases.items():
            with self.subTest(name):
                self.assertEqual(rerun.decide(run, newest, failures)[0], expected)


class MainTest(unittest.TestCase):
    def fake_api(self, responses):
        calls = []

        def api(path):
            calls.append(path)
            for prefix, response in responses.items():
                if path.startswith(prefix):
                    return response
            raise AssertionError(f"unexpected API call {path}")
        return api, calls

    def responses(self, other_runs=(), annotation_title=rerun.UNSUPPORTED_RUNNER_TITLE):
        run = run_record()
        runs = [{"id": 7, "head_repository": {"full_name": "a/b"}}, *other_runs]
        return {
            f"repos/{REPO}/actions/runs/7/jobs?": {"total_count": 3, "jobs": [
                {"id": 11, "name": UNSUPPORTED, "conclusion": "failure"},
                {"id": 12, "name": CONSEQUENCE, "conclusion": "failure"},
                {"id": 13, "name": OTHER, "conclusion": "success"}]},
            f"repos/{REPO}/actions/runs/7": run,
            f"repos/{REPO}/actions/workflows/3/runs?": {"workflow_runs": runs},
            f"repos/{REPO}/check-runs/11/annotations": [{"title": "", "message": "exit code 1"},
                                                        {"title": annotation_title, "message": "cannot run"}],
            f"repos/{REPO}/check-runs/12/annotations": [{"title": "", "message": "Check file selection"}],
        }

    def run_main(self, responses, *flags):
        api, calls = self.fake_api(responses)
        with patch.object(rerun, "gh_api", api), patch.object(rerun.subprocess, "run") as run_command, \
                patch("builtins.print"):
            self.assertEqual(rerun.main([*flags, REPO, "7"]), 0)
        return calls, run_command

    def test_reruns_failed_jobs(self):
        calls, run_command = self.run_main(self.responses())
        run_command.assert_called_once_with(["gh", "run", "rerun", "7", "--repo", REPO, "--failed"], check=True,
                                            timeout=60)
        self.assertIn("filter=latest", next(c for c in calls if "/jobs?" in c))
        listing = next(c for c in calls if "/workflows/3/runs?" in c)
        self.assertIn("branch=fix", listing)
        self.assertIn("event=pull_request", listing)
        # Only failed jobs are inspected.
        self.assertNotIn(f"repos/{REPO}/check-runs/13/annotations?per_page=100", calls)

    def test_dry_run_does_not_rerun(self):
        _, run_command = self.run_main(self.responses(), "--dry-run")
        run_command.assert_not_called()

    def test_other_annotation_title_does_not_rerun(self):
        _, run_command = self.run_main(self.responses(annotation_title="Something else"))
        run_command.assert_not_called()

    def test_newer_run_of_same_head_repository_wins(self):
        _, run_command = self.run_main(self.responses([{"id": 9, "head_repository": {"full_name": "a/b"}}]))
        run_command.assert_not_called()

    def test_newer_run_of_another_fork_is_ignored(self):
        _, run_command = self.run_main(self.responses([{"id": 9, "head_repository": {"full_name": "c/b"}},
                                                       {"id": 10, "head_repository": None}]))
        run_command.assert_called_once()


class ContractTest(unittest.TestCase):
    def test_helper_emits_the_title(self):
        helper = (ROOT / "packaging" / "ensure-container-platform.sh").read_text(encoding="utf-8")
        self.assertIn(f'UNSUPPORTED_RUNNER_TITLE="{rerun.UNSUPPORTED_RUNNER_TITLE}"', helper)
        self.assertIn("::error title=${UNSUPPORTED_RUNNER_TITLE}::", helper)

    def test_consequence_jobs_exist(self):
        names = {line.split("name:", 1)[1].strip() for path in WORKFLOWS.glob("*.yml")
                 for line in path.read_text(encoding="utf-8").splitlines() if line.strip().startswith("name:")}
        for job in rerun.CONSEQUENCE_JOBS:
            with self.subTest(job):
                self.assertIn(job, names)

    def test_watched_workflows_exist(self):
        text = (WORKFLOWS / "rerun-unsupported-runners.yml").read_text(encoding="utf-8")
        block = text.split("workflows:", 1)[1].split("types:", 1)[0]
        watched = {line.strip()[2:].strip() for line in block.splitlines() if line.strip().startswith("- ")}
        self.assertTrue(watched)
        self.assertLessEqual(watched, workflow_names())


if __name__ == "__main__":
    unittest.main()
