"""Execute every captured expression; unsupported paths remain open qualification."""
import base64
import hashlib
import json
import re
import subprocess
import tempfile
from collections import Counter, defaultdict
from copy import deepcopy
from dataclasses import replace
from functools import lru_cache
from pathlib import Path

from build import directory
from compare import STATISTICS, checked_results, compare, engine_statistics, statistics_apart
import layout
from upstream_capture import oracle_packages, source_commands, validate_evaluation, verify_facade
from upstream_inventory import REFERENCE, inventory
from verdict import Verdict

# The initial combined capture predates the separate public parser-profile hook.
# This is the exact parser_test.go digest at repository revision 2c846ef1fb.
INITIAL_PARSER_HOOK_SHA256 = "b576307090eedb78920303bd8024313fed8ee62029b02e7c75951563fbfb5be9"


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def load(capture, upstream):
    capture, upstream = directory(capture), directory(upstream)
    inventory(upstream)
    manifest = json.loads((capture / "manifest.json").read_bytes())
    if (manifest.get("schema_version") != 1 or manifest.get("reference") != "prometheus/prometheus"
            or manifest.get("commit") != REFERENCE):
        raise ValueError("expression capture reference changed")
    hashes = verify_facade(upstream, capture / "reference")
    if hashes != manifest["source_sha256"]:
        raise ValueError("expression capture source binding changed")
    added = {"promql/promqltest/netdata_capture_test.go":
             (layout.GO_CAPTURE / "evaluation_test.go").read_bytes()}
    if "promql/parser/netdata_capture_test.go" in manifest["added_sha256"]:
        name = "promql/parser/netdata_capture_test.go"
        raw = (layout.GO_CAPTURE / "parser_test.go").read_bytes()
        if manifest["added_sha256"][name] == INITIAL_PARSER_HOOK_SHA256:
            raw = (capture / "reference" / name).read_bytes()
            if hashlib.sha256(raw).hexdigest() != INITIAL_PARSER_HOOK_SHA256:
                raise ValueError("initial parser capture hook changed")
        added[name] = raw
    added |= oracle_packages()
    if {name: hashlib.sha256(raw).hexdigest() for name, raw in added.items()} != manifest["added_sha256"]:
        raise ValueError("expression capture hook binding changed")
    if any((capture / "reference" / name).read_bytes() != raw for name, raw in added.items()):
        raise ValueError("expression capture hook changed")
    paths = list((capture / "reference").rglob("*"))
    if any(path.is_symlink() for path in paths) or {
        path.relative_to(capture / "reference").as_posix() for path in paths if path.is_file()
    } != set(hashes) | set(added):
        raise ValueError("expression capture source roster changed")
    for name in ["evaluation-metadata.json", "evaluation.jsonl"]:
        if manifest["outputs"][name] != {"path": name, "sha256": digest(capture / name)}:
            raise ValueError("expression capture output digest changed")
    metadata = json.loads((capture / "evaluation-metadata.json").read_bytes())
    for field, value in [("go_version", "go1.27.1"), ("go_arch", "amd64"),
                         ("go_os", "linux"), ("unicode_version", "17.0.0")]:
        if metadata.get(field) != value:
            raise ValueError("expression capture toolchain profile changed")
    counts = validate_evaluation(metadata, capture, source_commands(upstream))
    entries = [json.loads(line) for line in (capture / "evaluation.jsonl").open()]
    return capture, upstream, hashes, entries, counts


def dataset_hex(dataset):
    dataset = deepcopy(dataset)
    for series in dataset["series"]:
        for label in series["labels"]:
            for key in ["name", "value"]:
                label[key] = base64.b64decode(label[key], validate=True).hex()
        for point in series.get("points", []):
            for kind in ("histogram", "float_histogram"):
                if kind not in point:
                    continue
                for side in ("positive_spans", "negative_spans"):
                    for span in point[kind].get(side) or []:
                        # Go accepts lowercase spellings too; the shared fixture requires its exported fields.
                        for original, target in (("offset", "Offset"), ("length", "Length")):
                            if original in span:
                                if target in span:
                                    raise ValueError("ambiguous histogram span field")
                                span[target] = span.pop(original)
    return dataset


def request_hex(request, dataset_id):
    result = deepcopy(request)
    source = (base64.b64decode(result.pop("query_bytes"), validate=True)
              if "query_bytes" in result else result.pop("query").encode())
    if "query" in result:
        raise ValueError("ambiguous expression bytes")
    result.update(expression=source.hex(), dataset_id=dataset_id)
    return result


HEX_BYTES = re.compile(r"(?:[0-9a-fA-F]{2})*")


def byte_base64(value):
    if type(value) is not str:
        raise ValueError("invalid candidate hex bytes")
    return _byte_base64(value)


@lru_cache(maxsize=1 << 20)
def _byte_base64(value):
    # Pure, and asked for the same label bytes over and over by a replay.
    if HEX_BYTES.fullmatch(value) is None:
        raise ValueError("invalid candidate hex bytes")
    return base64.b64encode(bytes.fromhex(value)).decode()


def _json_copy(value):
    """A copy of decoded JSON: dicts and lists are copied, strings, numbers and None are immutable."""
    if type(value) is dict:
        return {key: _json_copy(entry) for key, entry in value.items()}
    if type(value) is list:
        return [_json_copy(entry) for entry in value]
    return value


def _required(value, fields):
    for field in fields:
        value[field]  # noqa: B018 - a KeyError for a malformed result, as the former in-place rewrite raised


def _hex_fields(value, fields):
    """A copy of a dict, keys in order, with the named fields (which must be present) from hex to base64."""
    _required(value, fields)
    return {key: byte_base64(entry) if key in fields else _json_copy(entry) for key, entry in value.items()}


def _row_base64(row):
    _required(row, ("labels", "points"))
    out = {}
    for key, entry in row.items():
        if key == "labels":
            out[key] = [_hex_fields(label, ("name", "value")) for label in entry]
        elif key == "points":
            out[key] = [_hex_fields(point, ("string",) if point["kind"] == "string" else ()) for point in entry]
        else:
            out[key] = _json_copy(entry)
    return out


def result_base64(result):
    """The result with its byte fields in base64 instead of hex, as a new object that shares nothing mutable.

    Built field by field instead of deep-copied and rewritten in place: a replay converts millions of labels.
    """
    _required(result, ("rows", "warnings", "infos"))
    out = {}
    for key, entry in result.items():
        if key == "rows":
            out[key] = [_row_base64(row) for row in entry]
        elif key in ("warnings", "infos"):
            out[key] = [byte_base64(message) for message in entry]
        elif key == "error":
            out[key] = _hex_fields(entry, ("message",))
            if "parse_errors" in entry:
                out[key]["parse_errors"] = [_hex_fields(error, ("message",)) for error in entry["parse_errors"]]
        else:
            out[key] = _json_copy(entry)
    return out


def checked_candidate_ids(responses, groups, subject="query"):
    expected = [("dataset_id", group["id"]) if request is None else ("id", request["id"])
                for group in groups for request in [None, *group["requests"]]]
    if type(responses) is not list or len(responses) != len(expected):
        raise ValueError(f"candidate {subject} packet count changed")
    packets = []
    for row, (key, ident) in zip(responses, expected):
        if type(row) is not dict or row.get(key) != ident:
            raise ValueError(f"candidate {subject} packet order or identity changed")
        if key == "dataset_id":
            if row != {key: ident}:
                raise ValueError(f"candidate {subject} acknowledgement changed")
        else:
            packets.append(row)
    return packets


def checked_candidate_packets(responses, groups, subject="query"):
    results = []
    for row in checked_candidate_ids(responses, groups, subject):
        if not {"id", "result"} <= row.keys() <= {"id", "result", "observations"}:
            raise ValueError(f"candidate {subject} result is incomplete or unsupported")
        result = result_base64(row["result"])
        if result.get("id") != row["id"]:
            raise ValueError(f"candidate {subject} inner result identity changed")
        results.append(result)
    actual = {"schema_version": 1, "results": results}
    checked_results(actual)
    return actual


def qualify_outputs(entries, outputs, *, reference_checked=False):
    """Compare candidate outputs with the reference results of `entries`, case by case.

    An output that holds no valid result fails its case: one that says the helper program "stopped", and a result
    that checked_results refuses (two points in a row of a vector, for example).
    reference_checked: the caller has run checked_results on every entry's result.
    """
    if any(type(entry.get("exact_numeric")) is not bool for entry in entries):
        raise ValueError("expression lacks independently classified numeric contract")
    expected = {entry["request"]["id"]: entry for entry in entries}
    if len(expected) != len(entries):
        raise ValueError("duplicate required expression identity")
    actual, opened, broken = {}, {}, {}
    for row in outputs:
        ident = row.get("id")
        if ident not in expected or ident in actual or ident in opened or ident in broken:
            raise ValueError("unknown or duplicate candidate expression identity")
        if "unsupported" in row:
            if set(row) != {"id", "unsupported", "observations"}:
                raise ValueError("malformed unsupported expression outcome")
            opened[ident] = byte_base64(row["unsupported"])
        elif "stopped" in row:
            if set(row) != {"id", "stopped"}:
                raise ValueError("malformed stopped expression outcome")
            broken[ident] = ["stopped"]
        else:
            if set(row) not in [{"id", "result"}, {"id", "result", "observations"}]:
                raise ValueError("malformed candidate expression outcome")
            result = result_base64(row["result"])
            if result["id"] != ident:
                raise ValueError("candidate result identity differs")
            try:
                checked_results({"schema_version": 1, "results": [result]})
            except ValueError as error:
                broken[ident] = [f"malformed result: {error}"]
            else:
                actual[ident] = result
    if set(actual) | set(opened) | set(broken) != set(expected):
        raise ValueError("incomplete candidate expression roster")
    completed = [entry for entry in entries if entry["request"]["id"] in actual]
    if completed:
        comparison = compare(
            {"schema_version": 1, "results": [entry["result"] for entry in completed]},
            {"schema_version": 1, "results": [actual[entry["request"]["id"]] for entry in completed]},
            [{"id": entry["request"]["id"], "ordered": entry["source_command"]["ordered"]
              or entry["request"]["mode"] == "range", "exact_numeric": entry["exact_numeric"]}
             for entry in completed],
            # Every candidate result was checked on its own above, and their ids are the unique entry ids.
            reference_checked=reference_checked, candidate_checked=True)
    else:
        comparison = {"semantic_failures": {}, "bitwise_differences": [], "unexpected_results": [],
                      "semantic_pass": True, "bitwise_pass": True}
    passed = len(actual) - len(comparison["semantic_failures"])
    failures = comparison["semantic_failures"] | broken
    dispositions = [{"id": ident, "status": "open" if ident in opened else "fail" if ident in failures else "pass"}
                    for ident in expected]
    return {"required": len(expected), "completed": len(actual), "passed": passed,
            "failed": len(failures), "open": opened, "dispositions": dispositions,
            "semantic_failures": failures, "bitwise_differences": comparison["bitwise_differences"],
            "completed_semantic_pass": comparison["semantic_pass"],
            "semantic_pass": comparison["semantic_pass"] and not opened and not broken,
            "bitwise_pass": comparison["bitwise_pass"] and not opened and not broken}, actual


def numeric_contracts(entries, oracle, task):
    requests = task / "numeric-requests.json"
    requests.write_text(json.dumps([entry["request"] for entry in entries]) + "\n")
    with (
        (task / "numeric-reference.json").open("wb") as output,
        (task / "numeric-reference.stderr").open("wb") as errors,
    ):
        process = subprocess.run([str(oracle), "--analyze", str(requests)], stdout=output, stderr=errors,
                                 timeout=600, check=False)
    if process.returncode:
        raise RuntimeError(f"reference numeric analysis failed ({process.returncode})")
    document = json.loads((task / "numeric-reference.json").read_bytes())
    for field, value in [("schema_version", 1), ("commit", REFERENCE), ("go_version", "go1.27.1"),
                         ("go_arch", "amd64"), ("go_os", "linux"), ("unicode_version", "17.0.0")]:
        if document.get(field) != value:
            raise ValueError("numeric analysis reference profile changed")
    rows = document["analyses"]
    if len(rows) != len(entries):
        raise ValueError("incomplete numeric analysis roster")
    for entry, row in zip(entries, rows, strict=True):
        if (row["id"] != entry["request"]["id"] or row.get("error") is not None
                or type(row.get("exact_numeric")) is not bool):
            raise ValueError("numeric analysis identity, parse status or contract changed")
        entry["exact_numeric"] = row["exact_numeric"]


def check(capture, upstream, oracle, binary, *, page_size, output):
    """Replay every captured request through the query helper `binary`, with `page_size` samples per page."""
    if type(page_size) is not int or page_size < 1:
        raise ValueError("fixture page size must be positive")
    capture, upstream, hashes, entries, counts = load(capture, upstream)
    oracle = Path(oracle).expanduser().resolve(strict=True)
    binary = Path(binary).expanduser().resolve(strict=True)
    task = directory(tempfile.mkdtemp(prefix="query-compare-", dir=output))
    numeric_contracts(entries, oracle, task)
    grouped = defaultdict(list)
    for entry in entries:
        grouped[entry["dataset_id"]].append(entry)
    with (task / "requests.jsonl").open("w") as stream:
        for ident, group in grouped.items():
            dataset = json.loads((capture / "datasets" / (ident + ".json")).read_bytes())
            stream.write(json.dumps({"op": "dataset", "dataset_id": ident, "page_size": page_size,
                                     "dataset": dataset_hex(dataset)}, separators=(",", ":")) + "\n")
            for entry in group:
                stream.write(json.dumps(request_hex(entry["request"], ident), separators=(",", ":")) + "\n")
    with (task / "requests.jsonl").open("rb") as inputs, (task / "candidate.jsonl").open("wb") as answers, \
            (task / "candidate.stderr").open("wb") as errors:
        process = subprocess.run([str(binary)], stdin=inputs, stdout=answers, stderr=errors, timeout=600, check=False)
    if process.returncode:
        raise RuntimeError(f"expression candidate failed ({process.returncode}); evidence: {task.name}")
    responses = [json.loads(line) for line in (task / "candidate.jsonl").open()]
    acknowledgements = [row for row in responses if "dataset_id" in row]
    if acknowledgements != [{"dataset_id": ident} for ident in grouped]:
        raise ValueError("candidate dataset acknowledgement roster changed")
    outcomes = [row for row in responses if "dataset_id" not in row]
    report, actual = qualify_outputs(entries, outcomes)
    report["statistics"], report["statistics_differences"] = statistics_verdict(entries, outcomes, report)
    if verify_facade(upstream, capture / "reference") != hashes:
        raise ValueError("reference source changed during expression qualification")
    report.update(page_size=page_size, counts=counts, binary_sha256=digest(binary),
                  oracle_sha256=digest(oracle), exact_numeric_cases=sum(entry["exact_numeric"] for entry in entries),
                  numeric_request_sha256=digest(task / "numeric-requests.json"),
                  numeric_reference_sha256=digest(task / "numeric-reference.json"),
                  capture_manifest_sha256=digest(capture / "manifest.json"),
                  input_sha256=digest(task / "requests.jsonl"), candidate_sha256=digest(task / "candidate.jsonl"))
    (task / "candidate-wire.json").write_text(
        json.dumps({"schema_version": 1, "results": list(actual.values())}) + "\n"
    )
    (task / "report.json").write_text(json.dumps(report, indent=2) + "\n")
    reasons = Counter(
        base64.b64decode(reason).decode("utf-8", errors="backslashreplace") for reason in report["open"].values()
    )
    differences = report["statistics_differences"]
    summary = {key: report[key] for key in ["required", "completed", "passed", "failed"]} | {
        "open": len(report["open"]), "open_reasons": dict(reasons),
        "bitwise_differences": len(report["bitwise_differences"]), "statistics": report["statistics"],
        "statistics_differences": differences[:10]}
    # An open (unsupported) case fails like a semantic difference.
    verdict = Verdict.from_report(report, [*report["semantic_failures"], *report["open"]],
                                  [difference["id"] for difference in report["bitwise_differences"]],
                                  cases=report["required"], evidence=task, summary=summary)
    # This group records no known difference: a different judged figure fails its case as a different answer does.
    return replace(verdict, failing=verdict.failing + tuple(difference["id"] for difference in differences))


def statistics_verdict(entries, outcomes, report):
    """Compare the sample statistics of the passing successful answers with Prometheus's, as the case lists do.

    The group has no storage faults and no case of class R. Returns the counts and the cases whose judged figures
    differ (a case with figures on one side only differs too). Every helper answer of a query that ran must hold
    statistics.
    """
    engine = {outcome["id"]: engine_statistics(outcome) for outcome in outcomes}
    summary = {"compared": 0, "equal": dict.fromkeys(STATISTICS, 0), "not_compared": {"answer": 0, "error": 0}}
    differences = []
    for entry in entries:
        ident = entry["request"]["id"]
        if ident in report["semantic_failures"] or ident in report["open"]:
            summary["not_compared"]["answer"] += 1
            continue
        if entry["result"]["kind"] == "error":
            # A passing answer is the same error on both sides; each engine counts until it stops.
            summary["not_compared"]["error"] += 1
            continue
        summary["compared"] += 1
        expected = tuple(entry["stats"][figure] for figure in STATISTICS)
        actual = engine[ident]
        if actual is not None:
            for figure, mine, theirs in zip(STATISTICS, actual, expected):
                summary["equal"][figure] += mine == theirs
        if statistics_apart(expected, actual):
            differences.append({"id": ident, "prometheus": expected, "engine": actual})
    if not summary["compared"]:
        raise ValueError(f"upstream_evaluation compares the statistics of no case: {summary['not_compared']}")
    return summary, differences
