"""Compare owned/borrowed Rust kernels with independently captured pinned Go results."""
import json
from pathlib import Path
import subprocess
import tempfile

from build import directory
from histogram_reference import compare_declared, compare_value, fields, load
from verdict import Verdict

CUSTOM_BUCKETS_SCHEMA = -53

BORROWED = {
    "float-copy",
    "float-copy-to",
    "float-copy-to-schema",
    "float-iterator-set",
    "float-zero-bucket",
    "float-detect-reset",
    "float-zero-threshold",
    "float-equality-pair",
    "float-overflow",
}


# The engine never copies an integer histogram: it converts one to float on read (`integer-to-float`).
UNUSED_MODES = {"integer-copy", "integer-copy-to"}


def engine_reduction(case):
    """A resolution reduction the engine makes: to a coarser exponential schema, from an exponential one.

    Go's ReduceResolution also rejects other targets; the engine never asks for them, so they are not replayed.
    """
    if case["mode"] != "float-reduce-resolution":
        return True
    schema, target = case["request"]["input"]["schema"], case["request"]["target_schema"]
    return schema != CUSTOM_BUCKETS_SCHEMA and target != CUSTOM_BUCKETS_SCHEMA and target < schema


def without_bucket_index(mode, actual):
    """Go's result without Bucket.Index, which no PromQL path reads and the engine's bucket does not have.

    Bounds, count and inclusivity of every bucket are still compared; the bounds bit for bit.
    """
    def strip(bucket):
        return None if bucket is None else {key: value for key, value in bucket.items() if key != "index"}

    if mode == "float-zero-bucket":
        return {**actual, "bucket": strip(actual["bucket"])}
    if mode == "float-iterator-set" and actual["buckets"] is not None:
        return {**actual, "buckets": {route: None if buckets is None else [strip(bucket) for bucket in buckets]
                                      for route, buckets in actual["buckets"].items()}}
    return actual


def requests(data):
    inputs, expected = [], {}
    for case in data["cases"]:
        if case["mode"] in UNUSED_MODES or not engine_reduction(case):
            continue
        for borrowed in ([False, True] if case["mode"] in BORROWED else [False]):
            identity = case["id"] + (":borrowed" if borrowed else "")
            if identity in expected:
                raise ValueError("duplicate generated kernel identity")
            inputs.append({"id": identity, "mode": case["mode"], "request": case["request"], "borrowed": borrowed})
            expected[identity] = without_bucket_index(case["mode"], case["actual"])
    return inputs, expected


def compare_results(expected, output, exact_bits_ids=()):
    failures, bit_differences, seen = [], [], set()
    if type(output) is not list or len(output) != len(expected):
        raise ValueError("incomplete candidate kernel output")
    for result in output:
        fields(result, ("id", "actual"))
        identity = result["id"]
        if type(identity) is not str or identity not in expected or identity in seen:
            raise ValueError("unknown or duplicate candidate kernel identity")
        seen.add(identity)
        compare_value(expected[identity], result["actual"], identity, "actual", failures, bit_differences,
                      exact_bits=identity in exact_bits_ids)
    return {"semantic_pass": not failures, "bitwise_pass": not bit_differences and not failures,
            "cases": len(expected), "failures": failures, "bit_differences": bit_differences}


def compare_kernels(inputs, expected, output):
    exact_bits_ids = {
        row["id"]
        for row in inputs
        if row["mode"] in {"exponential-bound", "exponential-bound-table", "float-equality-pair", "float-overflow"}
    }
    return compare_results(expected, output, exact_bits_ids)


def check(capture, binary, *, output):
    """Replay a histogram capture through the kernel helper; bit differences are reported apart from failures."""
    data, counts = load(capture)
    binary = Path(binary).resolve(strict=True)
    inputs, expected = requests(data)
    task = directory(tempfile.mkdtemp(prefix="histogram-compare-", dir=output))
    payload = "".join(json.dumps(row, separators=(",", ":")) + "\n" for row in inputs)
    (task / "requests.jsonl").write_text(payload)
    result = subprocess.run([str(binary)], input=payload, text=True, capture_output=True, timeout=600, check=False)
    (task / "candidate.jsonl").write_text(result.stdout)
    (task / "candidate.stderr").write_text(result.stderr)
    if result.returncode:
        raise RuntimeError(f"kernel candidate failed ({result.returncode}); evidence: {task}")
    report = compare_kernels(inputs, expected, [json.loads(line) for line in result.stdout.splitlines()])
    report["source_counts"] = counts
    report["declared_bit_differences"] = []
    declared_failures = []
    for case in data["cases"]:
        compare_declared(case, declared_failures, report["declared_bit_differences"])
    if declared_failures:
        raise ValueError("captured Go kernel differs from its original declared assertion")
    (task / "report.json").write_text(json.dumps(report, indent=2) + "\n")
    return kernel_verdict(report, task)


def kernel_verdict(report, task):
    """The Verdict of a kernel comparison report: ids from its failures and bit_differences, counts as summary."""
    summary = {"failures": len(report["failures"]), "bit_differences": len(report["bit_differences"])}
    if "declared_bit_differences" in report:
        summary["declared_bit_differences"] = len(report["declared_bit_differences"])
    if "source_counts" in report:
        summary["source_counts"] = report["source_counts"]
    return Verdict.from_report(report, [failure["id"] for failure in report["failures"]],
                               [difference["id"] for difference in report["bit_differences"]],
                               cases=report["cases"], evidence=task, summary=summary)
