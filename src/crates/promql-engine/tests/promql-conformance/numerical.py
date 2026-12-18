"""Compare Rust numerical primitives with independently captured public Go math."""
import json
from pathlib import Path
import subprocess
import tempfile

from build import directory
from histogram import compare_results, kernel_verdict
from histogram_reference import compare_value
from numerical_reference import load


def check(capture, binary, *, output):
    """Replay a numerical capture through the kernel helper; bit differences are reported apart from failures."""
    data, counts = load(capture)
    binary = Path(binary).resolve(strict=True)
    inputs = [{key: row[key] for key in ("id", "mode", "request")} | {"borrowed": False} for row in data["cases"]]
    expected = {row["id"]: row["actual"] for row in data["cases"]}
    task = directory(tempfile.mkdtemp(prefix="numerical-compare-", dir=output))
    payload = "".join(json.dumps(row, separators=(",", ":")) + "\n" for row in inputs)
    (task / "requests.jsonl").write_text(payload)
    result = subprocess.run([str(binary)], input=payload, text=True, capture_output=True, timeout=600, check=False)
    (task / "candidate.jsonl").write_text(result.stdout)
    (task / "candidate.stderr").write_text(result.stderr)
    if result.returncode:
        raise RuntimeError(f"numerical candidate failed ({result.returncode}); evidence: {task}")
    exact = {row["id"] for row in inputs if row["mode"] == "math-frexp"
             or row["id"].startswith(("TestLog2:power:", "TestExp2:power:"))}
    report = compare_results(expected, [json.loads(line) for line in result.stdout.splitlines()], exact)
    report["source_counts"] = counts
    report["declared_bit_differences"] = []
    for row in data["cases"]:
        if row["declared"] is not None:
            # load() already enforces the exact original assertion's comparison rule.
            compare_value(row["declared"]["value"], row["actual"], row["id"], "declared", [],
                          report["declared_bit_differences"])
    (task / "report.json").write_text(json.dumps(report, indent=2) + "\n")
    return kernel_verdict(report, task)
