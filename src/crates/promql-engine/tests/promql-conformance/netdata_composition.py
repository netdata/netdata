"""Replay the private HTTP composition sweep on deterministic Netdata-shaped series."""
import reference_json

import argparse
import gzip
import json
from pathlib import Path
import subprocess

from query import checked_candidate_ids, dataset_hex, qualify_outputs, request_hex


def execute(fixture, groups, page_size, evaluator):
    packets = []
    for group in groups.values():
        packets.append(dict(op="dataset", dataset_id=group["id"], page_size=page_size,
                            dataset=dataset_hex(group["dataset"])))
        for request in group["requests"]:
            packet = request_hex(request, group["id"])
            if evaluator == "streaming":
                packet["evaluator"] = evaluator
            packets.append(packet)
    data = "".join(json.dumps(packet) + "\n" for packet in packets)
    result = subprocess.run([fixture.resolve()], input=data, text=True, stdout=subprocess.PIPE,
                            check=True, timeout=600)
    return checked_candidate_ids([json.loads(line) for line in result.stdout.splitlines()],
                                      groups.values())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("fixture", type=Path)
    parser.add_argument("--evaluator", choices=("current", "streaming"), default="current")
    parser.add_argument("--page-size", type=int, default=17)
    args = parser.parse_args()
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

    responses = execute(args.fixture, groups, args.page_size, args.evaluator)
    report, actual = qualify_outputs(entries, responses)
    lost = [entry["request"]["id"] for entry in entries if entry["result"]["kind"] != "error"
            and actual.get(entry["request"]["id"], {}).get("kind", "error") == "error"]
    print(json.dumps({key: report[key] for key in ("required", "passed", "open", "semantic_failures",
                                                   "bitwise_differences")} | {"success_to_error": lost}))
    return 0 if report["semantic_pass"] and report["bitwise_pass"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
