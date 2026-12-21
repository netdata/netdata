"""Capture the original outcomes of a case list through the oracle's --cases mode, and load them back.

The oracle reads and writes JSON Lines (oracle/cases.go). Its input gives each distinct dataset with its faults
once, followed by the requests that use it; its output is a header row, one answer row per request in input order,
and an end row with the count. Both are written and read one line at a time.
"""
import reference_json

import hashlib
import json
import subprocess
import tempfile
from pathlib import Path

from build import directory
from compare import checked_results
from histogram_reference import COMMIT, MODULE, input_ledger
from upstream_capture import verify_facade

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
# The header row of the --cases output: the oracle's provenance, with the version of the line format.
CASES_PROFILE = PROFILE | {"schema_version": 4}
# An answer row of the --cases output: the echoed request and its result, and Prometheus's sample statistics of a
# query that ran (every answer but a construction error).
ANSWER_FIELDS = {"request", "result"}
STATISTICS = ("total_queryable_samples", "samples_read", "peak_samples")
# An answer of the former one-document format, which stored files keep, also has the query's syntax trees and the
# evaluation header. Nothing compares them; only their types are checked.
STORED_SYNTAX_TREES = ("raw_ast", "prepared_ast", "executed_ast")
STORED_ANSWER_FIELDS = ANSWER_FIELDS | {"header", *STORED_SYNTAX_TREES}


def sha(path):
    with Path(path).open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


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


# The oracle's --cases mode writes the answers; the capture binds them to their inputs and sources. order.json holds
# the request ids in the order the cases were given; the input file groups them by dataset.
ARTIFACTS = ("inputs.jsonl", "order.json", "source.json", "original.jsonl", "original.stderr")


def wire_request(request):
    defaults = dict.fromkeys(
        ("time_ms", "start_ms", "end_ms", "step_ms", "lookback_ms", "subquery_step_ms"),
        0,
    )
    return defaults | request


def dataset_groups(rows):
    """The positions of `rows` grouped by equal dataset and equal faults, groups in order of first appearance.

    Each dataset object is encoded once to find its equals, so cases that share an object cost one encoding.
    """
    digests, groups = {}, {}
    for index, case in enumerate(rows):
        key = id(case["dataset"])
        if key not in digests:
            # `rows` keeps the object referenced, so its id is not reused while this runs.
            digests[key] = hashlib.sha256(json.dumps(case["dataset"], sort_keys=True).encode()).digest()
        groups.setdefault((digests[key], json.dumps(case["faults"], sort_keys=True)), []).append(index)
    return list(groups.values())


def input_rows(rows, groups):
    """The --cases input rows of `rows` grouped as `groups` (dataset_groups) says."""
    for number, members in enumerate(groups):
        ident = f"dataset-{number}"
        first = rows[members[0]]
        yield {"op": "dataset", "dataset_id": ident, "dataset": first["dataset"], "faults": first["faults"]}
        for index in members:
            yield {"op": "request", "dataset_id": ident, "request": rows[index]["request"]}


def write_input(path, rows):
    """Write the --cases input of `rows` to a new file; return the positions of `rows` in the order it asks them."""
    groups = dataset_groups(rows)
    with Path(path).open("x") as stream:
        for row in input_rows(rows, groups):
            stream.write(json.dumps(row, separators=(",", ":")) + "\n")
    return [index for members in groups for index in members]


def _lines(stream):
    """The JSON rows of a JSON Lines stream, one at a time; a last line without its newline was cut off.

    Every row is a JSON object, so a reader's None means the end of the stream and nothing else.
    """
    for line in stream:
        if not line.endswith(b"\n"):
            raise ValueError("the oracle's answers end in the middle of a line")
        row = json.loads(line)
        if type(row) is not dict:
            raise ValueError("a row of the oracle's JSON Lines is not a JSON object")
        yield row


def checked_statistics(value):
    """The sample statistics (total, read, peak) of an answer row: three non-negative integers."""
    if (type(value) is not dict or value.keys() != set(STATISTICS)
            or any(type(value[key]) is not int or value[key] < 0 for key in STATISTICS)):
        raise ValueError("the oracle's sample statistics are malformed")
    return tuple(value[key] for key in STATISTICS)


def _constructed(result):
    return not (result.get("kind") == "error" and (result.get("error") or {}).get("phase") == "construction")


def checked_answer(row, source, construction_errors=False, statistics=None, *, stored=False):
    """The result of one answer row of the oracle, checked against the case `source` it answers.

    The row of a query that ran holds its sample statistics; a construction error's row holds none. With a dict
    `statistics`, they are stored there under the case's id, as (total, read, peak) or None. A `stored` answer of
    the former format (_stored_answer) has no statistics.
    """
    request = wire_request(source["request"])
    if not stored and type(row) is dict and type(row.get("result")) is dict and _constructed(row["result"]):
        stats = checked_statistics(row.get("stats"))
        row = {key: value for key, value in row.items() if key != "stats"}
    else:
        stats = None
    if (
        type(row) is not dict
        or row.keys() != ANSWER_FIELDS
        or type(row["request"]) is not dict
        or row["request"] != request
        or any(
            type(row["request"][key]) is not type(value)
            for key, value in request.items()
        )
        or type(row["result"]) is not dict
        or row["result"].get("id") != source["request"]["id"]
    ):
        raise ValueError(
            "original cursor request, identity or phase evidence changed"
        )
    if not construction_errors and not _constructed(row["result"]):
        # A list that declares no construction errors must not gain one unnoticed.
        raise ValueError(
            f"original cursor case {source['request']['id']} failed to construct"
        )
    if statistics is not None:
        statistics[source["request"]["id"]] = stats
    return row["result"]


def _checked_profile(document, profile, fields):
    if (
        type(document) is not dict
        or document.keys() != profile.keys() | fields
        or any(
            type(document.get(key)) is not type(value) or document.get(key) != value
            for key, value in profile.items()
        )
    ):
        raise ValueError("original cursor profile or result roster changed")


def _validated(results, result_validator):
    expected = {"schema_version": 1, "results": results}
    try:
        (checked_results if result_validator is None else result_validator)(expected)
    except (KeyError, TypeError) as error:
        raise ValueError("original cursor result is incomplete or malformed") from error
    return expected


def read_answers(path, rows, order, *, construction_errors=False, result_validator=None, statistics=None):
    """The oracle's answers in the --cases output file `path`, as {schema_version, results} in the order of `rows`.

    `order` lists the positions of `rows` in the order the input file asked them (write_input). Only the results are
    kept; the echoed request of an answer is checked and dropped, and its sample statistics go to the dict
    `statistics` when one is given (checked_answer). A file without its end row, or with an end row that counts
    other cases, is incomplete and refused; so is a file of another schema version.
    """
    results = [None] * len(rows)
    with Path(path).open("rb") as stream:
        lines = _lines(stream)
        _checked_profile(next(lines, None), CASES_PROFILE | {"op": "header"}, set())
        for index in order:
            row = next(lines, None)
            if row is None or row.get("op") == "end":
                raise ValueError("the oracle's answers end before the last case: the output is incomplete")
            results[index] = checked_answer(row, rows[index], construction_errors, statistics)
        end = next(lines, None)
        if (end is None or end.keys() != {"op", "cases"} or end["op"] != "end"
                or type(end["cases"]) is not int or end["cases"] != len(order)):
            raise ValueError("the oracle's answers have no end row for this many cases: the output is incomplete")
        if next(lines, None) is not None:
            raise ValueError("the oracle's answers go on after their end row")
    if len(order) != len(rows) or None in results:
        raise ValueError("original cursor profile or result roster changed")
    return _validated(results, result_validator)


def checked_original(document, inputs, *, construction_errors=False, result_validator=None):
    """The answers of a document in the oracle's former --cases format: one object holding every answer.

    Only stored files predate the line format (data/public-hour-originals.json); a capture never writes one.
    """
    _checked_profile(document, PROFILE, {"cases"})
    if type(document["cases"]) is not list or len(document["cases"]) != len(inputs):
        raise ValueError("original cursor profile or result roster changed")
    return _validated([checked_answer(_stored_answer(row), source, construction_errors, stored=True)
                       for source, row in zip(inputs, document["cases"], strict=True)], result_validator)


def _stored_answer(row):
    """The request and result of an answer in the former format, after checking the fields only it has."""
    if (
        type(row) is not dict
        or row.keys() != STORED_ANSWER_FIELDS
        or any(type(row[key]) is not list for key in STORED_SYNTAX_TREES)
        or type(row["header"]) is not dict
    ):
        raise ValueError("original cursor request, identity or phase evidence changed")
    return {key: row[key] for key in ANSWER_FIELDS}


def _same_input(path, rows):
    """Whether the input file `path` holds exactly the --cases input of `rows`, compared one line at a time."""
    expected = input_rows(rows, dataset_groups(rows))
    with Path(path).open("rb") as stream:
        for line in stream:
            if not line.endswith(b"\n") or json.loads(line) != next(expected, None):
                return False
    return next(expected, None) is None


def read_inputs(reference):
    """The cases of a capture in the order they were given, from its input file and order.json.

    Cases with equal datasets share one dataset object, so a caller that groups them encodes each dataset once.
    """
    reference = directory(reference)
    order = json.loads((reference / "order.json").read_bytes())
    found, shared, current = {}, {}, None
    with (reference / "inputs.jsonl").open("rb") as stream:
        for row in _lines(stream):
            if row["op"] == "dataset":
                key = hashlib.sha256(json.dumps(row["dataset"], sort_keys=True).encode()).digest()
                current = (row["dataset_id"], shared.setdefault(key, row["dataset"]), row["faults"])
            elif current is None or row["dataset_id"] != current[0] or row["request"]["id"] in found:
                raise ValueError("original cursor dataset, faults or source binding changed")
            else:
                found[row["request"]["id"]] = {"request": row["request"], "dataset": current[1], "faults": current[2]}
    if type(order) is not list or len(order) != len(found) or set(order) != set(found):
        raise ValueError("original cursor dataset, faults or source binding changed")
    return [found[ident] for ident in order]


def load_reference(
    reference, inputs=None, *, construction_errors=False, result_validator=None, oracle=None, statistics=None
):
    """The capture's cases and answers; with `oracle`, also check that this oracle made them.

    With a dict `statistics`, Prometheus's sample statistics of each case go there (read_answers).
    """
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
        json.loads((reference / "order.json").read_bytes()) != [row["request"]["id"] for row in inputs]
        or not _same_input(reference / "inputs.jsonl", inputs)
        or manifest_digest(json.loads((reference / "source.json").read_bytes()))
        != binding["source_manifest_sha256"]
    ):
        raise ValueError("original cursor dataset, faults or source binding changed")
    order = [index for members in dataset_groups(inputs) for index in members]
    return inputs, read_answers(
        reference / "original.jsonl",
        inputs,
        order,
        construction_errors=construction_errors,
        result_validator=result_validator,
        statistics=statistics,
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
    parent,
):
    """Ask the oracle's --cases mode for every case's answer, below `parent`, and bind them to the pinned sources."""
    upstream = directory(upstream)
    oracle = Path(oracle).resolve(strict=True)
    source = verify_facade(upstream, upstream)
    if manifest_digest(source) != input_ledger()["source_manifest_sha256"]:
        raise ValueError("original cursor source changed")
    inputs = cases() if inputs is None else inputs
    ids = [row["request"]["id"] for row in inputs]
    if len(set(ids)) != len(ids):
        # order.json names the cases by id; the answers are matched to them by position.
        raise ValueError("two cases of the capture have the same request id")
    run = subprocess.run if process_runner is None else process_runner
    task = directory(
        tempfile.mkdtemp(prefix=subject + "-capture-", dir=directory(parent))
    )
    write_input(task / "inputs.jsonl", inputs)
    for name, value in (("order.json", ids), ("source.json", source)):
        (task / name).write_text(json.dumps(value, separators=(",", ":")) + "\n")
    digest = sha(oracle)
    with (
        (task / "original.jsonl").open("xb") as out,
        (task / "original.stderr").open("xb") as err,
    ):
        process = run(
            [str(oracle), "--cases", str(task / "inputs.jsonl")],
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
