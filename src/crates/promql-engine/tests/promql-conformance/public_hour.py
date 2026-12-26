"""Check the six public, exact hour-expression examples through the query helper."""

import hashlib
import json
import subprocess
import tempfile

from build import directory
import case_capture
import case_lists
import layout
import query
from verdict import Verdict

FIXTURE_SHA256 = "c1a870615bd5fe2daccebf5df87e267abc548dd0beec36865971691143a94108"


def cases():
    path = layout.DATA / "public-hour-originals.json"
    raw = path.read_bytes()
    if path.is_symlink() or hashlib.sha256(raw).hexdigest() != FIXTURE_SHA256:
        raise ValueError("independently declared public hour originals changed")
    fixture = json.loads(raw)
    dataset = fixture["dataset"]
    inputs = [
        {"request": row["request"], "dataset": dataset, "faults": {}}
        for row in fixture["default_original"]["cases"]
    ]
    # The stored answers predate the oracle's --cases mode and still carry the fault hooks' event logs; they are
    # one document, the format --cases wrote before its JSON Lines (case_capture.checked_original reads it).
    stored = fixture["default_original"]
    stored = stored | {"cases": [{key: value for key, value in row.items() if key != "events"}
                                 for row in stored["cases"]]}
    original = case_capture.checked_original(stored, inputs)
    entries = [
        {
            "request": source["request"],
            "result": result,
            "source_command": {"ordered": False},
            "exact_numeric": True,
        }
        for source, result in zip(inputs, original["results"], strict=True)
    ]
    for row in fixture["upstream_originals"]:
        inputs.append({"request": row["request"], "dataset": dataset, "faults": {}})
        entries.append(row | {"exact_numeric": True})
    return inputs, entries


def packets(page_size):
    if type(page_size) is not int or page_size < 1:
        raise ValueError("page size must be a positive integer")
    inputs, _ = cases()
    return case_lists.helper_packets(inputs, page_size)


def check(binary, *, page_size, output):
    """Replay the examples through the query helper `binary`; a bit difference fails too."""
    groups, payload = packets(page_size)
    task = directory(tempfile.mkdtemp(prefix="public-hour-compare-", dir=output))
    (task / "requests.jsonl").write_text(
        "".join(json.dumps(packet, separators=(",", ":")) + "\n" for packet in payload))
    with ((task / "requests.jsonl").open("rb") as inputs, (task / "candidate.jsonl").open("wb") as answers,
          (task / "candidate.stderr").open("wb") as errors):
        process = subprocess.run([str(binary)], stdin=inputs, stdout=answers, stderr=errors, timeout=600, check=False)
    if process.returncode:
        raise RuntimeError(f"public hour candidate failed ({process.returncode}); evidence: {task}")
    responses = [json.loads(line) for line in (task / "candidate.jsonl").read_bytes().splitlines()]
    query.checked_candidate_packets(responses, groups, "public hour")
    outputs = query.checked_candidate_ids(responses, groups, "public hour")
    _, entries = cases()
    report, _ = query.qualify_outputs(entries, outputs)
    return Verdict.from_report(report, [*report["semantic_failures"], *report["open"]],
                               [difference["id"] for difference in report["bitwise_differences"]],
                               cases=report["required"], evidence=task)
