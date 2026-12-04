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
RERUN_COMMAND = ["gh", "run", "rerun", "7", "--repo", REPO, "--failed"]


def run_record(**changes):
    run = {"id": 7, "name": "Build", "status": "completed", "conclusion": "failure", "run_attempt": 1,
           "workflow_id": 3, "event": "pull_request", "head_branch": "fix", "head_repository": {"full_name": "a/b"}}
    run.update(changes)
    return run


def workflow_files():
    """Map each workflow's name to its file."""
    files = {}
    for path in WORKFLOWS.glob("*.yml"):
        for line in path.read_text(encoding="utf-8").splitlines():
            if line.startswith("name:"):
                files[line.split(":", 1)[1].strip()] = path
    return files


def watched_workflows():
    text = (WORKFLOWS / "rerun-unsupported-runners.yml").read_text(encoding="utf-8")
    block = text.split("workflows:", 1)[1].split("types:", 1)[0]
    return {line.strip()[2:].strip() for line in block.splitlines() if line.strip().startswith("- ")}


class DecideTest(unittest.TestCase):
    def test_decisions(self):
        cases = {
            "only unsupported runners": (run_record(), 7, [(UNSUPPORTED, True)], True),
            "unsupported runner with its consequence job": (run_record(), 7,
                                                            [(UNSUPPORTED, True), (CONSEQUENCE, False)], True),
            "unsupported runner with another failure": (run_record(), 7, [(UNSUPPORTED, True), (OTHER, False)],
                                                        False),
            "same name failed differently": (run_record(), 7, [(UNSUPPORTED, True), (UNSUPPORTED, False)], False),
            "only other failures": (run_record(), 7, [(OTHER, False)], False),
            "only the consequence job": (run_record(), 7, [(CONSEQUENCE, False)], False),
            "no failed jobs": (run_record(), 7, [], False),
            "attempt below the limit": (run_record(run_attempt=rerun.MAX_ATTEMPTS - 1), 7, [(UNSUPPORTED, True)],
                                        True),
            "last attempt": (run_record(run_attempt=rerun.MAX_ATTEMPTS), 7, [(UNSUPPORTED, True)], False),
            "newer run exists": (run_record(), 8, [(UNSUPPORTED, True)], False),
            "run not listed": (run_record(), None, [(UNSUPPORTED, True)], False),
            "run still in progress": (run_record(status="in_progress", conclusion=None), 7, [(UNSUPPORTED, True)],
                                      False),
            "cancelled run": (run_record(conclusion="cancelled"), 7, [(UNSUPPORTED, True)], False),
        }
        for name, (run, newest, failures, expected) in cases.items():
            with self.subTest(name):
                self.assertEqual(rerun.decide(run, newest, failures)[0], expected)


class FakeGitHub:
    """Serves runs, jobs and annotations; each `gh run rerun` advances to the next scripted attempt."""

    def __init__(self, attempts, other_runs=()):
        self.attempts = attempts  # one (run changes, jobs, annotations by job id) per attempt
        self.current = 0
        self.polls_before_done = 1
        self.other_runs = list(other_runs)
        self.calls = []
        self.reruns = []

    def api(self, path):
        self.calls.append(path)
        run_changes, jobs, annotations = self.attempts[self.current]
        if path == f"repos/{REPO}/actions/runs/7":
            if self.polls_before_done:
                # The first poll after a re-run still sees the attempt that was re-run.
                self.polls_before_done -= 1
                return run_record(**self.attempts[self.current - 1][0]) if self.current else run_record(**run_changes)
            return run_record(**run_changes)
        if path.startswith(f"repos/{REPO}/actions/runs/7/jobs?"):
            return {"total_count": len(jobs), "jobs": jobs}
        if path.startswith(f"repos/{REPO}/actions/workflows/3/runs?"):
            return {"workflow_runs": [{"id": 7, "head_repository": {"full_name": "a/b"}}, *self.other_runs]}
        match = re.fullmatch(rf"repos/{REPO}/check-runs/(\d+)/annotations\?per_page=100", path)
        if match:
            return annotations.get(int(match[1]), [])
        raise AssertionError(f"unexpected API call {path}")

    def run(self, command, **kwargs):
        self.reruns.append(command)
        self.current += 1
        self.polls_before_done = 1


def flagged_attempt(attempt, title=rerun.UNSUPPORTED_RUNNER_TITLE, extra_jobs=()):
    jobs = [{"id": 11, "name": UNSUPPORTED, "conclusion": "failure"},
            {"id": 12, "name": CONSEQUENCE, "conclusion": "failure"},
            {"id": 13, "name": OTHER, "conclusion": "success"}, *extra_jobs]
    annotations = {11: [{"title": "", "message": "exit code 1"}, {"title": title, "message": "cannot run"}],
                   12: [{"title": "", "message": "Check file selection"}]}
    return {"run_attempt": attempt}, jobs, annotations


def passing_attempt(attempt):
    return {"run_attempt": attempt, "conclusion": "success"}, [{"id": 21, "name": UNSUPPORTED,
                                                               "conclusion": "success"}], {}


class MainTest(unittest.TestCase):
    def run_main(self, github, *flags):
        with patch.object(rerun, "gh_api", github.api), patch.object(rerun.subprocess, "run", github.run), \
                patch.object(rerun.time, "sleep"), patch("builtins.print"):
            self.assertEqual(rerun.main([*flags, REPO, "7"]), 0)

    def test_reruns_until_an_attempt_passes(self):
        github = FakeGitHub([flagged_attempt(1), flagged_attempt(2), passing_attempt(3)])
        self.run_main(github)
        self.assertEqual(github.reruns, [RERUN_COMMAND, RERUN_COMMAND])
        self.assertIn("filter=latest", next(c for c in github.calls if "/jobs?" in c))
        listing = next(c for c in github.calls if "/workflows/3/runs?" in c)
        self.assertIn("branch=fix", listing)
        self.assertIn("event=pull_request", listing)
        # Successful jobs need no annotation lookup.
        self.assertNotIn(f"repos/{REPO}/check-runs/13/annotations?per_page=100", github.calls)

    def test_stops_at_the_attempt_limit(self):
        github = FakeGitHub([flagged_attempt(n) for n in range(1, rerun.MAX_ATTEMPTS + 1)])
        self.run_main(github)
        self.assertEqual(len(github.reruns), rerun.MAX_ATTEMPTS - 1)

    def test_dry_run_does_not_rerun(self):
        github = FakeGitHub([flagged_attempt(1)])
        self.run_main(github, "--dry-run")
        self.assertEqual(github.reruns, [])

    def test_other_annotation_title_does_not_rerun(self):
        github = FakeGitHub([flagged_attempt(1, title="Something else")])
        self.run_main(github)
        self.assertEqual(github.reruns, [])

    def test_cancelled_job_does_not_rerun(self):
        timed_out = {"id": 14, "name": OTHER.replace("x86_64", "aarch64"), "conclusion": "cancelled"}
        github = FakeGitHub([flagged_attempt(1, extra_jobs=[timed_out])])
        self.run_main(github)
        self.assertEqual(github.reruns, [])
        self.assertNotIn(f"repos/{REPO}/check-runs/14/annotations?per_page=100", github.calls)

    def test_newer_run_of_same_head_repository_wins(self):
        github = FakeGitHub([flagged_attempt(1)], [{"id": 9, "head_repository": {"full_name": "a/b"}}])
        self.run_main(github)
        self.assertEqual(github.reruns, [])

    def test_newer_run_of_another_fork_is_ignored(self):
        github = FakeGitHub([flagged_attempt(1), passing_attempt(2)],
                            [{"id": 9, "head_repository": {"full_name": "c/b"}}, {"id": 10, "head_repository": None}])
        self.run_main(github)
        self.assertEqual(github.reruns, [RERUN_COMMAND])

    def test_jobs_are_paginated(self):
        pages = {1: [{"id": n, "conclusion": "success"} for n in range(100)], 2: [{"id": 100, "conclusion": "failure"}]}

        def api(path):
            page = int(re.search(r"[?&]page=(\d+)", path)[1])
            return {"total_count": 101, "jobs": pages[page]}
        with patch.object(rerun, "gh_api", api):
            self.assertEqual(rerun.unsettled_jobs(REPO, 7), [{"id": 100, "conclusion": "failure"}])


class ContractTest(unittest.TestCase):
    def test_helper_emits_the_title(self):
        helper = (ROOT / "packaging" / "ensure-container-platform.sh").read_text(encoding="utf-8")
        self.assertIn(f'UNSUPPORTED_RUNNER_TITLE="{rerun.UNSUPPORTED_RUNNER_TITLE}"', helper)
        self.assertIn("::error title=${UNSUPPORTED_RUNNER_TITLE}::", helper)

    def test_watched_workflows_exist(self):
        watched = watched_workflows()
        self.assertTrue(watched)
        self.assertLessEqual(watched, set(workflow_files()))

    def test_consequence_jobs_are_jobs_of_watched_workflows(self):
        files = workflow_files()
        job_names = {line.split(":", 1)[1].strip() for name in watched_workflows()
                     for line in files[name].read_text(encoding="utf-8").splitlines()
                     if re.match(r"    name:", line)}
        for job in rerun.CONSEQUENCE_JOBS:
            with self.subTest(job):
                self.assertIn(job, job_names)

    def test_platform_checks_skip_emulation_in_watched_workflows(self):
        # Every CI call of the probe must fail fast on native lanes and be re-run by the watched workflows.
        files = {path: name for name, path in workflow_files().items()}
        callers = 0
        for path in WORKFLOWS.glob("*.yml"):
            lines = path.read_text(encoding="utf-8").splitlines()
            for number, line in enumerate(lines):
                if re.search(r"ensure-container-platform\.sh|build-static\.sh", line) and "run:" in "".join(
                        lines[max(0, number - 6):number + 1]):
                    callers += 1
                    with self.subTest(file=path.name, line=number + 1):
                        self.assertIn(files[path], watched_workflows())
                        self.assertIn("SKIP_EMULATION", "\n".join(lines[max(0, number - 4):number]))
        self.assertGreaterEqual(callers, 6)


if __name__ == "__main__":
    unittest.main()
