"""Qualify exact metadata permutations and comparator calls against original Go."""
from itertools import zip_longest
import json
import os
import re
import shutil
import tempfile
from pathlib import Path

from build import directory, scratch_root
from float_literals import COMMIT, decode, digest, invoke, invoke_files, write_lines
from verdict import Verdict
from go_sort_cases import generate
import layout
from numerical_reference import PROFILE

SOURCES = {
    "src/slices/sort.go": "e6cd273b637e7dd2f547596c22e6236b92ae9b376f31ceb7b3c3269dd60a38df",
    "src/slices/zsortanyfunc.go": "50398783e085ac9cc1d7c6249ebe75a5cc4425dcdc6a4cc448ea6e7179126492",
    "src/slices/sort_test.go": "6f2fbfa62503650b6e76b380068587d581bfa0aa21335aa425fa21677fe02207",
    "src/math/bits/bits.go": "694e0114bda396589e8c993a3d7880a0b461da23ee64c272929a3a5b69c2acf2",
    "VERSION": "25eb74b09036e1ad894fb63b86cb0f0ee53342df8d2e2e860da4ff5079607758",
    "LICENSE": "911f8f5782931320f5b8d1160a76365b83aea6447ee6c04fa6d5591467db9dad",
}
# The requests and the answers are JSON Lines, written and read one case at a time.
FILES = {"go_sort.go", "sort-go", "requests.jsonl", "reference.jsonl",
         "original-tests.stdout", "original-tests.stderr"}


def capture(*, output):
    """Capture into a new directory below `output` and return it."""
    task = directory(tempfile.mkdtemp(prefix="go-sort-capture-", dir=output))
    private = task / "tmp"
    private.mkdir(mode=0o700)
    env = os.environ.copy()
    env.update(GOTOOLCHAIN="local", GO111MODULE="off", GOWORK="off", GOFLAGS="", GOAMD64="v1",
               GOPROXY="off", GOSUMDB="off", GOCACHE=str(scratch_root("go-build")),
               TMPDIR=str(directory(private)), GOTMPDIR=str(private))
    profile = decode(invoke(["go", "env", "-json", "GOROOT", *PROFILE], task, env, "profile"))
    runtime = directory(profile.pop("GOROOT"))
    if profile != PROFILE:
        raise ValueError("sort reference requires the pinned Go 1.27.1 / AMD64 profile")
    for relative, expected in SOURCES.items():
        if digest(runtime / relative) != expected:
            raise ValueError(f"pinned original owner changed: {relative}")
        destination = task / "go-source" / relative
        destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(runtime / relative, destination)
    shutil.copyfile(layout.GO_CAPTURE / "go_sort.go", task / "go_sort.go")
    invoke(["go", "test", "-count=1", "-p", "4", "-timeout=10m", "slices"], task, env, "original-tests")
    invoke(["go", "build", "-p", "4", "-o", task / "sort-go", task / "go_sort.go"], task, env, "build")
    requests, counts = generate()
    write_lines(task / "requests.jsonl", requests)
    invoke_files([task / "sort-go"], task, env, "reference", task / "requests.jsonl", task / "reference.jsonl")
    if any(digest(runtime / relative) != expected for relative, expected in SOURCES.items()):
        raise ValueError("original sort owners changed during capture")
    manifest = {"schema_version": 1, "runtime_commit": COMMIT, "profile": profile,
                "sources": SOURCES, "counts": counts, "required": len(requests),
                "generator_sha256": digest(layout.CASES / "go_sort_cases.py"),
                "files": {name: digest(task / name) for name in sorted(FILES)}}
    (task / "manifest.json").write_text(json.dumps(manifest, sort_keys=True, indent=2) + "\n")
    load(task)
    return task


def outcomes(raw, requests):
    return list(checked_outcomes(raw.splitlines(), requests))


def checked_outcomes(lines, requests):
    """The outcomes of the JSON lines `lines`, each checked against its request as it is read."""
    for line, request in zip_longest(lines, requests):
        if line is None or request is None:
            raise ValueError("incomplete sort outcomes")
        case = decode(line)
        if set(case) != {"id", "actual"} or case["id"] != request["id"]:
            raise ValueError("unbound sort identity")
        result = case["actual"]
        if (set(result) != {"items", "comparisons", "trace"} or type(result["items"]) is not list
                or type(result["comparisons"]) is not int or result["comparisons"] < 0
                or not re.fullmatch(r"[0-9a-f]{16}", result["trace"])):
            raise ValueError("malformed sort outcome")
        bounds, items = request["bounds"], result["items"]
        if len(items) != len(bounds):
            raise ValueError("changed sort item count")
        seen = set()
        for item in items:
            ordinal = item["ordinal"]
            if (set(item) != {"bound", "ordinal"} or type(ordinal) is not int
                    or not 0 <= ordinal < len(bounds) or ordinal in seen
                    or item["bound"] != bounds[ordinal]):
                raise ValueError("sort changed a bound/ordinal or duplicated an item")
            seen.add(ordinal)
        yield case


def same_lines(path, rows):
    """Whether the JSON lines of the file `path` are `rows`, compared one line at a time."""
    with path.open("rb") as stream:
        return all(line is not None and row is not None and decode(line) == row
                   for line, row in zip_longest(stream, rows))


def load(task):
    task = directory(task)
    manifest = decode((task / "manifest.json").read_bytes())
    if (manifest["schema_version"] != 1 or manifest["runtime_commit"] != COMMIT
            or manifest["profile"] != PROFILE or manifest["sources"] != SOURCES
            or manifest["generator_sha256"] != digest(layout.CASES / "go_sort_cases.py")
            or set(manifest["files"]) != FILES):
        raise ValueError("sort source contract changed")
    if (any(digest(task / name) != expected for name, expected in manifest["files"].items())
            or any(digest(task / "go-source" / name) != expected for name, expected in SOURCES.items())
            or digest(task / "go_sort.go") != digest(layout.GO_CAPTURE / "go_sort.go")):
        raise ValueError("sort source capture changed")
    requests, counts = generate()
    if (not same_lines(task / "requests.jsonl", requests) or manifest["counts"] != counts
            or manifest["required"] != len(requests)):
        raise ValueError("sort input identities changed")
    with (task / "reference.jsonl").open("rb") as stream:
        for _ in checked_outcomes(stream, requests):
            pass
    return requests


def compare_outcomes(reference, actual):
    """The differing fields of two sequences of outcomes, compared case by case."""
    failures = []
    for expected, candidate in zip_longest(reference, actual):
        if expected is None or candidate is None or expected["id"] != candidate["id"]:
            raise ValueError("candidate sort identities changed")
        failures += [{"id": expected["id"], "path": "actual." + key} for key in ("items", "comparisons", "trace")
                     if expected["actual"][key] != candidate["actual"][key]]
    return failures


def check(capture, binary, *, output):
    """Replay a sort capture through the kernel helper, reading both answer files one case at a time."""
    requests = load(capture)
    binary = Path(binary).expanduser().resolve(strict=True)
    binary_hash = digest(binary)
    task = directory(tempfile.mkdtemp(prefix="go-sort-compare-", dir=output))
    write_lines(task / "requests.jsonl", (
        {"id": case["id"], "mode": "sort-metadata", "borrowed": True, "request": {"bounds": case["bounds"]}}
        for case in requests))
    invoke_files([binary], task, os.environ.copy(), "candidate", task / "requests.jsonl", task / "candidate.jsonl")
    if digest(binary) != binary_hash:
        raise ValueError("sort candidate changed during comparison")
    with (Path(capture) / "reference.jsonl").open("rb") as reference, (task / "candidate.jsonl").open("rb") as actual:
        failures = compare_outcomes(checked_outcomes(reference, requests), checked_outcomes(actual, requests))
    report = {"required": len(requests), "pass": not failures, "failures": failures,
              "binary_sha256": binary_hash, "reference_sha256": digest(Path(capture) / "reference.jsonl")}
    (task / "report.json").write_text(json.dumps(report, sort_keys=True, indent=2) + "\n")
    return Verdict(cases=len(requests), failing=tuple(dict.fromkeys(failure["id"] for failure in failures)),
                   evidence=task)
