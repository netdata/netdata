#!/usr/bin/env python3
"""Re-run the failed jobs of a workflow run while they fail only because their runner could not run their platform.

Some GitHub-hosted arm64 runners cannot run 32-bit ARM code. Lanes meant to run natively fail fast on them in
packaging/ensure-container-platform.sh, which leaves an error annotation titled UNSUPPORTED_RUNNER_TITLE. Another
attempt usually gets a runner that can run the lane, and is much faster than emulating it. After each re-run the
script waits for the new attempt and decides again, so retries do not depend on a re-run triggering this script anew.
The optional attempt is the one that triggered this invocation; an older attempt is stale and is left alone.

Usage: rerun-unsupported-runners.py [--dry-run] <owner/repo> <run id> [<attempt>]
"""

import json
import subprocess
import sys
import time
from urllib.parse import urlencode

UNSUPPORTED_RUNNER_TITLE = "Runner cannot run the target platform"
# Attempts in total, including the first one; enough that a lane rarely keeps landing on unsupported runners.
MAX_ATTEMPTS = 5
# Jobs that fail whenever an upstream job did not succeed, so re-running the upstream job fixes them too.
CONSEQUENCE_JOBS = {
    "Test Consolidated Artifacts (Source)",  # build.yml, on pull requests
}
# Job conclusions that leave nothing to re-run.
SETTLED = {"success", "skipped", "neutral"}
# Attempts take at least 20 minutes, so polling slowly costs little and spares the API rate limit.
POLL_SECONDS = 180


def gh(*args):
    """Run a read-only gh command, retrying transient API errors."""
    for attempt in range(3):
        try:
            return subprocess.check_output(["gh", *args], text=True, timeout=60)
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
            if attempt == 2:
                raise
            time.sleep(15)


def gh_api(path):
    return json.loads(gh("api", path))


def newest_run_id(repo, run):
    """The newest listed run of the same workflow, event, branch and head repository, if any."""
    query = urlencode({"branch": run["head_branch"], "event": run["event"], "per_page": 30})
    runs = gh_api(f"repos/{repo}/actions/workflows/{run['workflow_id']}/runs?{query}")["workflow_runs"]
    head = (run.get("head_repository") or {}).get("full_name")
    ids = [r["id"] for r in runs if head and (r.get("head_repository") or {}).get("full_name") == head]
    return max(ids, default=None)


def unsettled_jobs(repo, run_id):
    jobs = []
    page = 1
    while True:
        query = urlencode({"filter": "latest", "per_page": 100, "page": page})
        result = gh_api(f"repos/{repo}/actions/runs/{run_id}/jobs?{query}")
        jobs += result["jobs"]
        if not result["jobs"] or len(jobs) >= result["total_count"]:
            return [job for job in jobs if job["conclusion"] not in SETTLED]
        page += 1


def ran_on_unsupported_runner(repo, job):
    # Only a failed job carries the helper's annotation; a cancelled or timed-out job needs a person.
    if job["conclusion"] != "failure":
        return False
    annotations = gh_api(f"repos/{repo}/check-runs/{job['id']}/annotations?per_page=100")
    return any(annotation.get("title") == UNSUPPORTED_RUNNER_TITLE for annotation in annotations)


def decide(run, newest_id, failures):
    """Return (rerun, reason). failures lists (job name, ran on an unsupported runner) for every unsettled job."""
    if run["status"] != "completed" or run["conclusion"] != "failure":
        return False, f"the run is {run['status']} ({run['conclusion']}), not a completed failure"
    if run["run_attempt"] >= MAX_ATTEMPTS:
        return False, f"attempt {run['run_attempt']} is the last of {MAX_ATTEMPTS}"
    # Re-running an older run would also cancel the newer one through the workflow's concurrency group.
    if newest_id != run["id"]:
        return False, "a newer run of this workflow exists for the same branch and event"
    unsupported = sorted(name for name, flagged in failures if flagged)
    others = sorted(name for name, flagged in failures if not flagged and name not in CONSEQUENCE_JOBS)
    if not unsupported:
        return False, "no failed job ran on an unsupported runner"
    if others:
        return False, "other jobs did not succeed: " + "; ".join(others)
    return True, "jobs that ran on unsupported runners: " + "; ".join(unsupported)


def completed_attempt_after(repo, run_id, attempt):
    while True:
        time.sleep(POLL_SECONDS)
        try:
            run = gh_api(f"repos/{repo}/actions/runs/{run_id}")
        except (subprocess.SubprocessError, ValueError):
            # An API outage must not end hours of waiting; the job timeout bounds the loop.
            continue
        if run["run_attempt"] > attempt and run["status"] == "completed":
            return run


def request_rerun(repo, run):
    try:
        subprocess.run(["gh", "run", "rerun", str(run["id"]), "--repo", repo, "--failed"], check=True, timeout=60)
    except subprocess.SubprocessError:
        # GitHub may have accepted the request despite the error.
        time.sleep(15)
        if gh_api(f"repos/{repo}/actions/runs/{run['id']}")["run_attempt"] <= run["run_attempt"]:
            raise


def main(argv):
    dry_run = "--dry-run" in argv
    args = [arg for arg in argv if arg != "--dry-run"]
    if len(args) not in (2, 3):
        print(__doc__.strip().splitlines()[-1], file=sys.stderr)
        return 2
    repo, run_id = args[:2]
    run = gh_api(f"repos/{repo}/actions/runs/{run_id}")
    if len(args) == 3 and int(args[2]) < run["run_attempt"]:
        print(f"{run['name']} run {run_id}: attempt {args[2]} is stale, the run is at attempt {run['run_attempt']}.")
        return 0
    while True:
        failures = [(job["name"], ran_on_unsupported_runner(repo, job)) for job in unsettled_jobs(repo, run_id)]
        rerun, reason = decide(run, newest_run_id(repo, run), failures)
        print(f"{run['name']} run {run_id} attempt {run['run_attempt']}: "
              f"{'re-running' if rerun else 'not re-running'}, {reason}.", flush=True)
        if not rerun or dry_run:
            return 0
        request_rerun(repo, run)
        run = completed_attempt_after(repo, run_id, run["run_attempt"])


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
