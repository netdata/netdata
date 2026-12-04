#!/usr/bin/env python3
"""Re-run the failed jobs of a workflow run when they failed only because their runner could not run their platform.

Some GitHub-hosted arm64 runners cannot run 32-bit ARM code. Lanes meant to run natively fail fast on them in
packaging/ensure-container-platform.sh, which leaves an error annotation titled UNSUPPORTED_RUNNER_TITLE. Another
attempt usually gets a runner that can run the lane, and is much faster than emulating it.

Usage: rerun-unsupported-runners.py [--dry-run] <owner/repo> <run id>
"""

import json
import subprocess
import sys
from urllib.parse import urlencode

UNSUPPORTED_RUNNER_TITLE = "Runner cannot run the target platform"
# Attempts in total, including the first one; enough that a lane rarely keeps landing on unsupported runners.
MAX_ATTEMPTS = 5
# Jobs that fail whenever an upstream job did not succeed, so re-running the upstream job fixes them too.
CONSEQUENCE_JOBS = {
    "Test Consolidated Artifacts (Source)",  # build.yml, on pull requests
}


def gh_api(path):
    return json.loads(subprocess.check_output(["gh", "api", path], text=True, timeout=60))


def newest_run_id(repo, run):
    """The newest listed run of the same workflow, event, branch and head repository, if any."""
    query = urlencode({"branch": run["head_branch"], "event": run["event"], "per_page": 30})
    runs = gh_api(f"repos/{repo}/actions/workflows/{run['workflow_id']}/runs?{query}")["workflow_runs"]
    head = (run.get("head_repository") or {}).get("full_name")
    ids = [r["id"] for r in runs if head and (r.get("head_repository") or {}).get("full_name") == head]
    return max(ids, default=None)


def failed_jobs(repo, run_id):
    jobs = []
    page = 1
    while True:
        query = urlencode({"filter": "latest", "per_page": 100, "page": page})
        result = gh_api(f"repos/{repo}/actions/runs/{run_id}/jobs?{query}")
        jobs += result["jobs"]
        if not result["jobs"] or len(jobs) >= result["total_count"]:
            return [job for job in jobs if job["conclusion"] == "failure"]
        page += 1


def ran_on_unsupported_runner(repo, job):
    annotations = gh_api(f"repos/{repo}/check-runs/{job['id']}/annotations?per_page=100")
    return any(annotation.get("title") == UNSUPPORTED_RUNNER_TITLE for annotation in annotations)


def decide(run, newest_id, failures):
    """Return (rerun, reason). failures maps each failed job name to whether it ran on an unsupported runner."""
    if run["status"] != "completed" or run["conclusion"] != "failure":
        return False, f"the run is {run['status']} ({run['conclusion']}), not a completed failure"
    if run["run_attempt"] >= MAX_ATTEMPTS:
        return False, f"attempt {run['run_attempt']} is the last of {MAX_ATTEMPTS}"
    # Re-running an older run would also cancel the newer one through the workflow's concurrency group.
    if newest_id != run["id"]:
        return False, "a newer run of this workflow exists for the same branch and event"
    unsupported = sorted(name for name, flagged in failures.items() if flagged)
    others = sorted(name for name, flagged in failures.items() if not flagged and name not in CONSEQUENCE_JOBS)
    if not unsupported:
        return False, "no failed job ran on an unsupported runner"
    if others:
        return False, "other jobs failed too: " + "; ".join(others)
    return True, "jobs that ran on unsupported runners: " + "; ".join(unsupported)


def main(argv):
    dry_run = "--dry-run" in argv
    args = [arg for arg in argv if arg != "--dry-run"]
    if len(args) != 2:
        print(__doc__.strip().splitlines()[-1], file=sys.stderr)
        return 2
    repo, run_id = args
    run = gh_api(f"repos/{repo}/actions/runs/{run_id}")
    failures = {job["name"]: ran_on_unsupported_runner(repo, job) for job in failed_jobs(repo, run_id)}
    rerun, reason = decide(run, newest_run_id(repo, run), failures)
    print(f"{run['name']} run {run_id} attempt {run['run_attempt']}: {'re-running' if rerun else 'not re-running'}, "
          f"{reason}.")
    if rerun and not dry_run:
        subprocess.run(["gh", "run", "rerun", str(run_id), "--repo", repo, "--failed"], check=True, timeout=60)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
