"""Compare almost.Equal with the Go original; the classic bucket sequences of the same capture are the inputs of
classic_replay and classic_mutation, which run them through the engine's classic kernels."""
import json
from pathlib import Path
import subprocess
import tempfile

from build import directory
from classic_reference import load, validate_declaration, validate_outcome
from histogram import kernel_verdict
from histogram_reference import compare_value, fields


def compare_steps(identity, expected, actual, failures, differences):
    for index, (go, candidate) in enumerate(zip(expected, actual)):
        path = f"actual.steps[{index}]"
        for key in ("panicked", "input_after"):
            if go[key] != candidate[key]:
                failures.append(
                    {"id": identity, "path": path + "." + key, "reason": "changed exact backing mutation or panic"}
                )
        if go["result"] is None or candidate["result"] is None:
            if go["result"] != candidate["result"]:
                failures.append({"id": identity, "path": path + ".result", "reason": "changed result existence"})
            continue
        for key in ("value", "reciprocal"):
            compare_value(
                go["result"][key],
                candidate["result"][key],
                identity,
                path + ".result." + key,
                failures,
                differences,
            )
        for key in (
            "quantile",
            "negative_reciprocal_infinite",
            "positive_reciprocal_infinite",
            "less_than_positive_infinity",
        ):
            if go["result"][key] != candidate["result"][key]:
                failures.append(
                    {
                        "id": identity,
                        "path": path + ".result." + key,
                        "reason": "changed diagnostic or composed outcome",
                    }
                )


def compare_outcomes(cases, output):
    expected = {row["id"]: row for row in cases}
    if type(output) is not list or len(output) != len(expected):
        raise ValueError("incomplete classic candidate output")
    failures, differences, seen = [], [], set()
    for row in output:
        fields(row, ("id", "actual"))
        identity = row["id"]
        if type(identity) is not str or identity not in expected or identity in seen:
            raise ValueError("unknown or duplicate classic candidate identity")
        seen.add(identity)
        source, actual = expected[identity], row["actual"]
        try:
            validate_outcome(source["mode"], source["request"], actual)
            validate_declaration(source | {"actual": actual})
        except ValueError as error:
            failures.append({"id": identity, "path": "actual", "reason": str(error)})
            continue
        if source["mode"] == "almost-equal":
            if actual != source["actual"]:
                failures.append({"id": identity, "path": "actual", "reason": "changed almost.Equal outcome"})
            continue
        compare_steps(identity, source["actual"]["steps"], actual["steps"], failures, differences)
    return {"semantic_pass": not failures, "bitwise_pass": not failures and not differences,
            "cases": len(expected), "failures": failures, "bit_differences": differences}


def check(capture, binary, *, output):
    """Replay the almost.Equal cases of a classic capture through the kernel helper.

    Its classic-buckets steps are not replayed here: Go's BucketQuantile and BucketFraction have no single engine
    counterpart. classic_replay runs every step through the engine's replay kernel from Go's state before it, and
    classic_mutation every run of quantiles through its mutating kernel.
    """
    loaded, counts = load(capture)
    cases = [row for row in loaded if row["mode"] == "almost-equal"]
    binary = Path(binary).resolve(strict=True)
    task = directory(tempfile.mkdtemp(prefix="classic-compare-", dir=output))
    inputs = [{key: row[key] for key in ("id", "mode", "request")} | {"borrowed": True} for row in cases]
    payload = "".join(json.dumps(row, separators=(",", ":")) + "\n" for row in inputs)
    (task / "requests.jsonl").write_text(payload)
    result = subprocess.run([str(binary)], input=payload, text=True, capture_output=True, timeout=600, check=False)
    (task / "candidate.jsonl").write_text(result.stdout)
    (task / "candidate.stderr").write_text(result.stderr)
    if result.returncode:
        raise RuntimeError(f"classic candidate failed ({result.returncode}); evidence: {task}")
    report = compare_outcomes(cases, [json.loads(line) for line in result.stdout.splitlines()])
    report["source_counts"], report["declared_bit_differences"] = counts, []
    for row in loaded:
        if row["mode"] == "classic-buckets" and row["declared"] is not None:
            compare_value(
                row["declared"]["value"],
                row["actual"]["steps"][0]["result"]["value"],
                row["id"],
                "declared.value",
                [],
                report["declared_bit_differences"],
            )
    (task / "report.json").write_text(json.dumps(report, indent=2) + "\n")
    return kernel_verdict(report, task)
