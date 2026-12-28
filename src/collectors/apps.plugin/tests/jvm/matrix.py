#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Run the pinned Linux amd64 HotSpot matrix with local Docker images. No downloads."""
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import secrets
from statistics import median
import subprocess as sp
import sys
import tempfile

BUILDER = "maven@sha256:6fdc855a6ed81d288ca7ca37ac6ff5e9308b612485c0801d70b25a858c83d237"
IMAGES = {
    8: "eclipse-temurin@sha256:cba57bb506447fab0e462a01b9ef71b511a0c5cd182c5b05834702daa23cebff",
    11: "eclipse-temurin@sha256:018cce17ccb96115bcdaa2d6d463d776a9342801825f5e60fe55d8adbed3eb95",
    17: "eclipse-temurin@sha256:7b3f930567d8ba7b2abb76dda6a57a4ee8d626e561358e59913dd10a86284acf",
    21: "eclipse-temurin@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b",
    25: "eclipse-temurin@sha256:daac5882d913911e9e6a8636545b89fa774963a97a2f18f57825d288246ff15a",
}
FLAGS = {"serial": "SerialGC", "parallel": "ParallelGC", "g1": "G1GC", "concurrent": "G1GC",
         "z": "ZGC", "shenandoah": "ShenandoahGC"}
POLICY = {"serial": 1, "parallel": 2, "g1": 3, "concurrent": 3}
MISSING, PRESENT = 0, 1
MIB = 1024**2

# Reference.java emits the first six counters. live.c adds a state per counter and the JVM timer.
THREADS, CLASSES, HEAP, YOUNG, FULL, PHASES, TICKS = range(7)
EVENTS = (YOUNG, FULL, PHASES)
HERE = Path(__file__).resolve().parent
DECODER = HERE.parents[1] / "jvm" / "perfdata.c"


def rise(series):
    base, held, released = [median(series[i:i+3]) for i in (0, 3, 6)]
    return held - max(base, released)


def validate_sample(before, decoded, after, version, policy):
    """Compare one decoded snapshot against the two MXBean readings that bracket it."""
    assert len(before) == len(after) == 6 and len(decoded) == 16
    assert decoded[:2] == [version, policy], ("layout", decoded[:2])
    states, values = decoded[2::2], decoded[3::2]
    for field in (THREADS, CLASSES):
        assert before[field] == after[field], ("reference moved", before, after)
        assert states[field] == PRESENT and values[field] == before[field], ("independent", values, before)
    assert states[TICKS] == (MISSING if version == 25 else PRESENT)
    assert all(value == 0 for state, value in zip(states, values) if state != PRESENT)
    if policy:
        assert all(states[i] == PRESENT for i in (HEAP, YOUNG, FULL)), ("heap or GC", states)
        for field in (YOUNG, FULL):
            assert before[field] == values[field] == after[field], ("GC events", before, values, after)
    else:
        assert all(states[i] != PRESENT for i in (HEAP, *EVENTS)), ("unqualified layout", states)
    if policy == POLICY["g1"] and version >= 11:
        assert states[PHASES] == PRESENT
        if version >= 21:
            assert before[PHASES] == values[PHASES] == after[PHASES]
        else:
            assert before[PHASES] == after[PHASES] == -1
    else:
        assert states[PHASES] != PRESENT
    return states, values


def validate(lines, version, mode, keep):
    assert len(lines) == 27
    policy = POLICY.get(mode, 0)
    low, high, samples = [], [], []
    for i in range(0, len(lines), 3):
        before, decoded, after = lines[i:i+3]
        samples.append(validate_sample(before, decoded, after, version, policy))
        low.append(min(before[HEAP], after[HEAP]))
        high.append(max(before[HEAP], after[HEAP]))

    def series(index):
        return [values[index] for _, values in samples]

    threads = series(THREADS)
    assert threads == [threads[0] + n for n in (0, 0, 0, 5, 5, 5, 0, 0, 0)], threads
    if version != 25:
        ticks = series(TICKS)
        # A sampled JVM clock can repeat between close observations. Require
        # forward progress on each plateau, separately from the real stop/resume.
        assert all(b >= a for a, b in zip(ticks, ticks[1:])), ticks
        assert all(ticks[i+2] > ticks[i] for i in (0, 3, 6)), ticks
    for field in EVENTS:
        counts = series(field)
        assert all(a <= b for a, b in zip(counts, counts[1:]))
        assert all(counts[i] == counts[i+1] == counts[i+2] for i in (0, 3, 6)), ("idle GC", counts)
    if policy:
        assert series(YOUNG)[-1] > series(YOUNG)[0]
        if mode != "concurrent":
            assert series(FULL)[-1] > series(FULL)[0]
        if policy == POLICY["g1"] and version >= 11:
            phases = series(PHASES)
            if mode == "concurrent":
                assert phases[-1] > phases[0]
            else:
                assert phases[-1] == phases[0] == 0

    # Heap use can move between MXBean reads. Use the least favorable end
    # of each bracket, including the surrounding baseline and release.
    result = {"reference_min_mib": rise(high[:3] + low[3:6] + high[6:])/MIB,
              "reference_max_mib": rise(low[:3] + high[3:6] + low[6:])/MIB}
    if policy:
        result["estimate_mib"] = rise(series(HEAP))/MIB
        final_states, final = samples[-1]
        _, initial = samples[0]
        result["events"] = [final[i] - initial[i] if final_states[i] == PRESENT else None for i in EVENTS]
    for name in ("reference_min_mib", "reference_max_mib", "estimate_mib"):
        if name in result:
            value = result[name]
            assert (value > 20 if keep else abs(value) < 10), (name, keep, result)
    return result


def matrix():
    cases = [(v, m) for v in IMAGES for m in FLAGS if v >= 17 or m in POLICY]
    label = "org.netdata.test.java.study=signals-" + secrets.token_hex(6)
    docker = ["docker", "run", "--rm", "--pull=never", "--network", "none", "--label", label,
              "--cpus=2", "--memory=768m", "--pids-limit=190"]
    with tempfile.TemporaryDirectory() as tmp:
        lab = Path(tmp) / "lab"
        lab.mkdir(mode=0o755)
        lab.chmod(0o755)
        sp.run(["gcc", "-static", "-O2", "-Wall", "-Wextra", "-Werror", "-std=c11",
                str(DECODER), str(HERE / "live.c"), "-o", str(lab / "measure")], check=True)
        (lab / "Reference.java").write_bytes((HERE / "Reference.java").read_bytes())
        sp.run([*docker, "--user", f"{os.getuid()}:{os.getgid()}", "-v", f"{lab}:/lab", "--entrypoint",
                "javac", BUILDER, "--release", "8", "-Xlint:-options", "-d", "/lab", "/lab/Reference.java"],
               check=True)

        def run(case):
            version, mode = case
            extra = ["-XX:+ExplicitGCInvokesConcurrent"] if mode == "concurrent" else []
            proc = sp.run([*docker, "--user", "65534:65534", "-v", f"{lab}:/lab:ro", "--entrypoint",
                           "/lab/measure", IMAGES[version], "-Ddiscard=false", "-Xms96m", "-Xmx192m",
                           "-XX:ActiveProcessorCount=2", "-XX:+Use" + FLAGS[mode], *extra, "-cp", "/lab", "Reference"],
                          timeout=80, capture_output=True, text=True)
            if proc.returncode:
                diagnostics = [s for s in proc.stderr.splitlines() if s.startswith(("fixture check", "decoder status"))]
                raise RuntimeError((case, proc.returncode, diagnostics))
            lines = [list(map(int, row.split())) for row in proc.stdout.splitlines()]
            try:
                pair = [validate(lines[:27], version, mode, True), validate(lines[27:], version, mode, False)]
            except AssertionError as error:
                raise RuntimeError(case) from error
            return str(version) + "-" + mode, dict(keep=pair[0], discard=pair[1])

        with ThreadPoolExecutor(4) as pool:
            return dict(pool.map(run, cases))


if __name__ == "__main__":
    if not __debug__:
        sys.exit("Run the matrix without -O")
    print(json.dumps(matrix(), sort_keys=True))
