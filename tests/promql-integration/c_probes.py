# SPDX-License-Identifier: GPL-3.0-or-later
"""The helpers the C probes share: each probe compiles production sources with shims in a private directory and
runs the result there.
"""

import hashlib
import json
import os
import subprocess
import time

import places

REPO = places.REPOSITORY
# The longest a compiler or a probe may run.
COMMAND_SECONDS = 600


def safe_directory(path):
    value = path.resolve(strict=True)
    if not value.is_dir() or len(value.parts) < 4 or len(str(value)) < 10:
        raise RuntimeError(f"unsafe fixture directory: {path}")
    return value


def private_directory(path):
    """`path`, resolved, when it is a directory that only this user can enter; else RuntimeError."""
    value = safe_directory(path)
    if value.stat().st_uid != os.getuid() or value.stat().st_mode & 0o077:
        raise RuntimeError(f"fixture ownership or permissions differ from the required private directory: {path}")
    return value


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def execute(run, name, command):
    with (run / f"{name}.stdout").open("w") as stdout, (run / f"{name}.stderr").open("w") as stderr:
        process = subprocess.Popen(command, cwd=run, stdout=stdout, stderr=stderr)
        (run / f"{name}.process.json").write_text(json.dumps({
            "pid": process.pid, "argv": command, "started": time.time(),
        }, indent=2) + "\n")
        try:
            status = process.wait(timeout=COMMAND_SECONDS)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
            raise RuntimeError(f"{name} did not finish in {COMMAND_SECONDS} seconds and was stopped: "
                               f"{' '.join(command)}") from None
        except BaseException:
            # An interrupt: end and reap this exact child before the run removes its directory.
            process.kill()
            process.wait()
            raise
    (run / f"{name}.exit.json").write_text(json.dumps({"exit": status}) + "\n")
    return status


def json_lines(path):
    """The JSON object lines of a probe's output; a line that is not one is skipped (a crash leaves a partial one)."""
    rows = []
    for line in path.read_text().splitlines():
        try:
            row = json.loads(line)
        except ValueError:
            continue
        if isinstance(row, dict):
            rows.append(row)
    return rows


def compiled(run, status):
    """Raise RuntimeError with the compiler's messages when the compile step failed."""
    if status:
        raise RuntimeError(f"compiling the probe failed (exit {status}):\n"
                           + (run / "compile.stderr").read_text()[-4000:])


def finished(run, name, status, passed):
    """Raise RuntimeError with the probe's output when it failed."""
    if status or not passed:
        raise RuntimeError(f"the {name} step failed (exit {status}); its output:\n"
                           + (run / f"{name}.stdout").read_text()[-4000:]
                           + (run / f"{name}.stderr").read_text()[-2000:])
