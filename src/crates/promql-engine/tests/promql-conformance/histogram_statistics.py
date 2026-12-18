"""Compare borrowed histogram statistic kernels with independently executed Go calls."""
import json
from pathlib import Path
import subprocess
import tempfile

from build import directory
from histogram import kernel_verdict
from histogram_reference import compare_value, fields
from histogram_statistics_reference import load, validate_outcome


def compare_outcomes(cases, output):
    expected = {row["id"]: row for row in cases}
    if type(output) is not list or len(output) != len(expected):
        raise ValueError("incomplete statistic candidate output")
    failures, bit_differences, seen = [], [], set()
    for result in output:
        fields(result, ("id", "actual"))
        identity = result["id"]
        if type(identity) is not str or identity not in expected or identity in seen:
            raise ValueError("unknown or duplicate statistic candidate identity")
        seen.add(identity)
        source, actual = expected[identity], result["actual"]
        try:
            validate_outcome(source["mode"], source["request"], actual)
        except ValueError as error:
            failures.append({"id": identity, "path": "actual", "reason": str(error)})
            continue
        for key in ("value", "reciprocal"):
            compare_value(source["actual"][key], actual[key], identity, "actual." + key, failures, bit_differences)
        for key in ("negative_reciprocal_infinite", "positive_reciprocal_infinite", "less_than_positive_infinity",
                    "greater_than_compensation_threshold"):
            if source["actual"][key] != actual[key]:
                failures.append({"id": identity, "path": "actual." + key, "reason": "changed expression outcome"})
        if source["declared"] is not None:
            compare_value(source["declared"]["value"], actual["value"], identity, "declared.value", failures, [])
    return {"semantic_pass": not failures, "bitwise_pass": not failures and not bit_differences,
            "cases": len(expected), "failures": failures, "bit_differences": bit_differences}


def check(capture, binary, *, output):
    """Replay a statistic capture through the kernel helper; bit differences are reported apart from failures."""
    cases, counts = load(capture)
    binary = Path(binary).resolve(strict=True)
    task = directory(tempfile.mkdtemp(prefix="histogram-statistics-compare-", dir=output))
    inputs = [{key: row[key] for key in ("id", "mode", "request")} | {"borrowed": True} for row in cases]
    payload = "".join(json.dumps(row, separators=(",", ":")) + "\n" for row in inputs)
    (task / "requests.jsonl").write_text(payload)
    result = subprocess.run([str(binary)], input=payload, text=True, capture_output=True, timeout=600, check=False)
    (task / "candidate.jsonl").write_text(result.stdout)
    (task / "candidate.stderr").write_text(result.stderr)
    if result.returncode:
        raise RuntimeError(f"statistic candidate failed ({result.returncode}); evidence: {task}")
    report = compare_outcomes(cases, [json.loads(line) for line in result.stdout.splitlines()])
    report["source_counts"], report["declared_bit_differences"] = counts, []
    for row in cases:
        if row["declared"] is not None:
            compare_value(
                row["declared"]["value"],
                row["actual"]["value"],
                row["id"],
                "declared.value",
                [],
                report["declared_bit_differences"],
            )
    (task / "report.json").write_text(json.dumps(report, indent=2) + "\n")
    return kernel_verdict(report, task)
