"""Replay precise engine requests against frozen original Go outcomes."""
import json
import subprocess
import tempfile
from copy import deepcopy
from pathlib import Path

from protocol_primitives import digest
from query import result_base64
from verdict import Verdict

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent
REFERENCE = HERE / "precision-original.json"


def source_identity():
    return {path.relative_to(ROOT).as_posix(): digest(path)
            for path in sorted((ROOT / "src").rglob("*.rs"))}


def check(binary, *, output):
    """Replay the nine original requests at pages 1, 17 and 1024; a failing id is `<request id>:page<N>`."""
    binary, reference = Path(binary).resolve(strict=True), REFERENCE.resolve(strict=True)
    original = json.loads(reference.read_bytes())
    if (original["schema_version"] != 1 or original["reference"]["commit"] !=
            "5241a27fe3c6983549fccc32f6e65917408c63cd"):
        raise ValueError("original reference identity changed")
    cases = original["cases"]
    if len(cases) != 9 or len({case["request"]["id"] for case in cases}) != len(cases):
        raise ValueError("original precision roster changed")
    task = Path(tempfile.mkdtemp(prefix="precision-", dir=output))
    sources, identity = source_identity(), digest(binary)
    failures = []
    for page_size in (1, 17, 1024):
        packets = []
        for case in cases:
            dataset = deepcopy(case["dataset"])
            dataset["page_size"] = page_size
            packets.extend((dataset, case["request"]))
        raw = b"".join(json.dumps(value).encode() + b"\n" for value in packets)
        (task / f"page-{page_size}.input.jsonl").write_bytes(raw)
        process = subprocess.run([str(binary)], input=raw, capture_output=True, timeout=600)
        (task / f"page-{page_size}.output.jsonl").write_bytes(process.stdout)
        (task / f"page-{page_size}.stderr").write_bytes(process.stderr)
        if process.returncode:
            raise ValueError(f"query fixture exited {process.returncode}; see {task}")
        actual = [json.loads(value) for value in process.stdout.splitlines()]
        if len(actual) != len(packets):
            raise ValueError("incomplete candidate precision output")
        for case, acknowledgement, got in zip(cases, actual[::2], actual[1::2]):
            ident = case["request"]["id"]
            if acknowledgement.get("dataset_id") != ident or got.get("id") != ident:
                raise ValueError("candidate precision request identity changed")
            result = result_base64(got["result"])
            if result != case["expected"]:
                failures.append({"id": ident, "page_size": page_size,
                                 "original": case["expected"], "candidate": result})
    if digest(binary) != identity or source_identity() != sources:
        raise ValueError("candidate source or binary changed during precision replay")
    result = {"schema_version": 1, "cases": len(cases), "comparisons": len(cases) * 3,
              "page_sizes": [1, 17, 1024], "failures": failures,
              "source_sha256": sources, "binary_sha256": identity,
              "reference_sha256": digest(reference), "reference": original["reference"],
              "scope": original["scope"], "http_router_executed": False}
    (task / "comparison.json").write_text(json.dumps(result, indent=2) + "\n")
    return Verdict(cases=result["comparisons"],
                   failing=tuple(f"{failure['id']}:page{failure['page_size']}" for failure in failures),
                   evidence=task, summary={"failures": failures})

