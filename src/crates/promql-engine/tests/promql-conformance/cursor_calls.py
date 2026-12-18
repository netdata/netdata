"""Capture complete original cursor outcomes and qualify paged candidate replay."""
import reference_json

import base64
import hashlib
import json
import subprocess
import tempfile
from collections import Counter
from copy import deepcopy
from pathlib import Path

from build import directory, scratch_root
from capture import verify_facade
from compare import checked_results
from histogram_reference import COMMIT, MODULE, input_ledger
from query import checked_candidate_ids, dataset_hex, qualify_outputs, request_hex

INPUT_SHA256 = "8e571234c7f841b4c89059dc2934981869968bb87bb1017cc0d1f53444b9186d"
PROFILE = {
    "schema_version": 1,
    "commit": COMMIT,
    "reference": MODULE,
    "go_version": "go1.27.1",
    "go_os": "linux",
    "go_arch": "amd64",
    "unicode_version": "17.0.0",
}


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def manifest_digest(value):
    return hashlib.sha256(
        json.dumps(value, sort_keys=True, separators=(",", ":")).encode()
    ).hexdigest()


def cases():
    path = reference_json.fixture_path("cursor-original-inputs.json")
    if sha(path) != INPUT_SHA256:
        raise ValueError("independently declared cursor inputs changed")
    result = json.loads(path.read_bytes())
    if (
        type(result) is not list
        or len(result) != 82
        or len({row["request"]["id"] for row in result}) != len(result)
    ):
        raise ValueError("cursor input roster changed")
    return result


# The oracle's --cases mode writes the answers; the capture binds them to their inputs and sources.
ARTIFACTS = ("inputs.json", "source.json", "original.json", "original.stderr")


def wire_request(request):
    defaults = dict.fromkeys(
        ("time_ms", "start_ms", "end_ms", "step_ms", "lookback_ms", "subquery_step_ms"),
        0,
    )
    return defaults | request


def checked_original(document, inputs, *, construction_errors=False, result_validator=None):
    if (
        type(document) is not dict
        or document.keys() != PROFILE.keys() | {"cases"}
        or any(
            type(document.get(key)) is not type(value) or document.get(key) != value
            for key, value in PROFILE.items()
        )
        or type(document["cases"]) is not list
        or len(document["cases"]) != len(inputs)
    ):
        raise ValueError("original cursor profile or result roster changed")
    results = []
    for source, row in zip(inputs, document["cases"], strict=True):
        request = wire_request(source["request"])
        if (
            type(row) is not dict
            or row.keys()
            != {
                "request",
                "result",
                "header",
                "raw_ast",
                "prepared_ast",
                "executed_ast",
            }
            or type(row["request"]) is not dict
            or row["request"] != request
            or any(
                type(row["request"][key]) is not type(value)
                for key, value in request.items()
            )
            or type(row["result"]) is not dict
            or row["result"].get("id") != source["request"]["id"]
            or any(
                type(row[key]) is not list
                for key in ("raw_ast", "prepared_ast", "executed_ast")
            )
            or type(row["header"]) is not dict
        ):
            raise ValueError(
                "original cursor request, identity or phase evidence changed"
            )
        if (
            not construction_errors
            and row["result"].get("kind") == "error"
            and (row["result"].get("error") or {}).get("phase") == "construction"
        ):
            # A list that declares no construction errors must not gain one unnoticed.
            raise ValueError(
                f"original cursor case {source['request']['id']} failed to construct"
            )
        results.append(row["result"])
    expected = {"schema_version": 1, "results": results}
    try:
        (checked_results if result_validator is None else result_validator)(expected)
    except (KeyError, TypeError) as error:
        raise ValueError("original cursor result is incomplete or malformed") from error
    return expected


def load_reference(
    reference, inputs=None, *, construction_errors=False, result_validator=None, oracle=None
):
    """The capture's cases and answers; with `oracle`, also check that this oracle made them."""
    reference = directory(reference)
    binding = json.loads((reference / "binding.json").read_bytes())
    inputs = cases() if inputs is None else inputs
    if (
        type(binding) is not dict
        or binding.keys()
        != {"commit", "cases", "source_manifest_sha256", "oracle_sha256", "files"}
        or binding["commit"] != COMMIT
        or type(binding["cases"]) is not int
        or binding["cases"] != len(inputs)
        or binding["source_manifest_sha256"] != input_ledger()["source_manifest_sha256"]
        or type(binding["files"]) is not dict
        or binding["files"].keys() != set(ARTIFACTS)
    ):
        raise ValueError("original cursor binding or artifact roster changed")
    for name, digest in binding["files"].items():
        path = reference / name
        if path.is_symlink() or sha(path) != digest:
            raise ValueError("original cursor artifact changed")
    if oracle is not None and sha(Path(oracle)) != binding["oracle_sha256"]:
        # A re-check must ask the program that gave the stored answers.
        raise ValueError("the oracle is not the one that made this capture")
    if (
        json.loads((reference / "inputs.json").read_bytes()) != inputs
        or manifest_digest(json.loads((reference / "source.json").read_bytes()))
        != binding["source_manifest_sha256"]
    ):
        raise ValueError("original cursor dataset, faults or source binding changed")
    return inputs, checked_original(
        json.loads((reference / "original.json").read_bytes()),
        inputs,
        construction_errors=construction_errors,
        result_validator=result_validator,
    )


def capture(
    upstream,
    oracle,
    inputs=None,
    subject="cursor-call",
    *,
    construction_errors=False,
    result_validator=None,
    process_runner=None,
    parent=None,
):
    """Ask the oracle's --cases mode for every case's answer and bind the answers to the pinned sources."""
    upstream = directory(upstream)
    oracle = Path(oracle).resolve(strict=True)
    source = verify_facade(upstream, upstream)
    if manifest_digest(source) != input_ledger()["source_manifest_sha256"]:
        raise ValueError("original cursor source changed")
    inputs = cases() if inputs is None else inputs
    run = subprocess.run if process_runner is None else process_runner
    task = directory(
        tempfile.mkdtemp(prefix=subject + "-capture-", dir=directory(parent or scratch_root()))
    )
    for name, value in (("inputs.json", inputs), ("source.json", source)):
        (task / name).write_text(json.dumps(value, separators=(",", ":")) + "\n")
    digest = sha(oracle)
    with (
        (task / "original.json").open("xb") as out,
        (task / "original.stderr").open("xb") as err,
    ):
        process = run(
            [str(oracle), "--cases", str(task / "inputs.json")],
            stdout=out,
            stderr=err,
            timeout=600,
            check=False,
        )
    if (
        process.returncode
        or verify_facade(upstream, upstream) != source
        or sha(oracle) != digest
    ):
        raise ValueError(
            f"original cursor capture failed or source changed; evidence: {task}"
        )
    # load_reference below checks the original answers with the files they are bound to; once is enough.
    (task / "binding.json").write_text(
        json.dumps(
            {
                "commit": COMMIT,
                "cases": len(inputs),
                "source_manifest_sha256": manifest_digest(source),
                "oracle_sha256": digest,
                "files": {name: sha(task / name) for name in ARTIFACTS},
            },
            indent=2,
        )
        + "\n"
    )
    load_reference(
        task,
        inputs,
        construction_errors=construction_errors,
        result_validator=result_validator,
        oracle=oracle,
    )
    print(json.dumps({"capture": str(task), "cases": len(inputs)}), flush=True)
    return task


def candidate_packets(inputs, page_size):
    groups = [
        {"id": row["request"]["id"], "requests": [row["request"]]} for row in inputs
    ]
    rows = []
    for source, group in zip(inputs, groups, strict=True):
        # Fault messages use the fixture's UTF-8 string transport.
        rows.append(
            {
                "op": "dataset",
                "dataset_id": group["id"],
                "page_size": page_size,
                "dataset": dataset_hex(source["dataset"]),
                "faults": deepcopy(source.get("faults", {})),
            }
        )
        rows.append(request_hex(source["request"], group["id"]))
    return groups, rows


def query_order(ordered, request):
    value = ordered(request) if callable(ordered) else ordered
    if type(value) is not bool:
        raise ValueError("cursor ordering contract must be boolean")
    return value or request["mode"] == "range"


def qualify(
    reference,
    binary,
    page_size=1024,
    inputs=None,
    subject="cursor-call",
    exact_numeric=False,
    ordered=True,
    *,
    construction_errors=False,
    process_runner=None,
):
    reference = directory(reference)
    binary = Path(binary).resolve(strict=True)
    inputs, expected = load_reference(
        reference, inputs, construction_errors=construction_errors
    )
    if type(page_size) is not int or page_size < 1:
        raise ValueError("page size must be positive")
    task = directory(
        tempfile.mkdtemp(prefix=subject + "-compare-", dir=scratch_root())
    )
    groups, rows = candidate_packets(inputs, page_size)
    (task / "requests.jsonl").write_text(
        "".join(json.dumps(row) + "\n" for row in rows)
    )
    with (
        (task / "requests.jsonl").open("rb") as inputs_stream,
        (task / "candidate.jsonl").open("xb") as out,
        (task / "candidate.stderr").open("xb") as err,
    ):
        run = subprocess.run if process_runner is None else process_runner
        process = run(
            [str(binary)],
            stdin=inputs_stream,
            stdout=out,
            stderr=err,
            timeout=600,
            check=False,
        )
    if process.returncode:
        raise ValueError(f"cursor candidate failed; evidence: {task}")
    responses = [
        json.loads(line) for line in (task / "candidate.jsonl").read_text().splitlines()
    ]
    # An "unsupported" answer is an outcome of its case, not a broken replay.
    report, _ = qualify_outputs(
        [
            {
                "request": row["request"],
                "result": result,
                "source_command": {"ordered": query_order(ordered, row["request"])},
                "exact_numeric": exact_numeric,
            }
            for row, result in zip(inputs, expected["results"], strict=True)
        ],
        checked_candidate_ids(responses, groups, "cursor"),
    )
    report.update(
        cases=len(inputs),
        page_size=page_size,
        binary_sha256=sha(binary),
        reference_sha256=sha(reference / "original.json"),
        input_sha256=sha(task / "requests.jsonl"),
        output_sha256=sha(task / "candidate.jsonl"),
    )
    (task / "report.json").write_text(json.dumps(report, indent=2) + "\n")
    print(
        json.dumps(
            {key: report[key] for key in ("cases", "semantic_pass", "bitwise_pass")}
            | {
                "failures": len(report["semantic_failures"]),
                "unsupported": len(report["open"]),
                "unsupported_reasons": Counter(
                    base64.b64decode(reason).decode("utf-8", errors="backslashreplace")
                    for reason in report["open"].values()
                ),
                "paired_bits": len(report["bitwise_differences"]),
                "evidence": str(task),
            }
        ),
        flush=True,
    )
    return report
