"""Replay the private HTTP composition sweep on deterministic Netdata-shaped series."""
import reference_json

import gzip
import json
from pathlib import Path
import subprocess

from query import checked_candidate_ids, dataset_hex, qualify_outputs, request_hex
from verdict import Verdict


def execute(fixture, groups, page_size):
    packets = []
    for group in groups.values():
        packets.append(dict(op="dataset", dataset_id=group["id"], page_size=page_size,
                            dataset=dataset_hex(group["dataset"])))
        packets.extend(request_hex(request, group["id"]) for request in group["requests"])
    data = "".join(json.dumps(packet) + "\n" for packet in packets)
    result = subprocess.run([fixture.resolve()], input=data, text=True, stdout=subprocess.PIPE,
                            check=True, timeout=600)
    return checked_candidate_ids([json.loads(line) for line in result.stdout.splitlines()], groups.values())


def check(binary, *, page_size):
    """Replay the stored sweep through the query helper `binary`; a bit difference fails too."""
    queries = json.loads(reference_json.fixture_path("netdata-composition-queries.json").read_bytes())
    with gzip.open(reference_json.fixture_path("netdata-composition-capture.json.gz"), "rt") as source:
        capture = json.load(source)
    if len(queries) != 1440 or len({query for query, _ in queries}) != len(queries):
        raise ValueError("composition expression roster changed")

    groups = {name: {"id": name, "dataset": data, "requests": []}
              for name, data in capture["datasets"].items()}
    entries = []
    for index, (expression, scope) in enumerate(queries):
        for mode in ("instant", "range"):
            ident = f"netdata-{index:04d}-{mode}"
            request = dict(id=ident, query=expression, mode=mode, profile="upstream-tests",
                           time_ms=5000, start_ms=4000, end_ms=6000, step_ms=1000,
                           lookback_ms=300000, subquery_step_ms=1000)
            groups[scope]["requests"].append(request)
            ordered = expression.startswith(("sort(", "sort_desc(", "sort_by_label(", "sort_by_label_desc("))
            entries.append(dict(request=request, result=capture["expected"][ident],
                                exact_numeric=True, source_command={"ordered": ordered}))
    if len(capture["expected"]) != len(entries):
        raise ValueError("composition reference roster changed")

    responses = execute(Path(binary), groups, page_size)
    report, actual = qualify_outputs(entries, responses)
    lost = [entry["request"]["id"] for entry in entries if entry["result"]["kind"] != "error"
            and actual.get(entry["request"]["id"], {}).get("kind", "error") == "error"]
    return Verdict.from_report(report, [*report["semantic_failures"], *report["open"]],
                               [difference["id"] for difference in report["bitwise_differences"]],
                               cases=report["required"], summary={"passed": report["passed"], "success_to_error": lost})
