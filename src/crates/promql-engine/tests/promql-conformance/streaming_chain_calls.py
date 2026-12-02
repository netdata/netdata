#!/usr/bin/env python3
"""Compare the explicitly selected streaming evaluator with the pinned Prometheus query oracle."""
import argparse
import json
import subprocess
import sys
import tempfile
from pathlib import Path

from build import directory
from compare import compare
from info_calls import ORACLE_SHA256, checked_original, sha
from info_cases import series
from query import checked_candidate_packets, dataset_hex, request_hex


HERE = Path(__file__).resolve().parent
CRATE = HERE.parents[1]
SOURCES = ("src/streaming.rs", "src/streaming/cursor.rs", "src/streaming/computed.rs",
           "src/streaming/query.rs", "src/range_rolling.rs", "src/execution.rs",
           "src/bin/query_fixture.rs")


def source_hashes():
    files = {CRATE / name for name in SOURCES}
    for module in tuple(sys.modules.values()):
        filename = getattr(module, "__file__", None)
        if filename:
            path = Path(filename).resolve()
            if path.parent == HERE and path.suffix == ".py":
                files.add(path)
    return {str(path.relative_to(CRATE)): sha(path) for path in sorted(files)}


def cases():
    rows = []
    for metric in ("counter_total", "gauge"):
        for instance, scale in (("a", 1), ("b", 2)):
            labels = {"__name__": metric, "instance": instance, "job": "worker"}
            points = []
            for sec in range(1, 1211):
                value = sec if metric == "counter_total" else sec % 37 - 18
                points.append((sec * 1000, value * scale, "float"))
            rows.append(series(labels, points))
    sparse = [(0, 99), (1000, 2**54), (2000, 0), (2500, "7ff0000000000002"),
              (3000, 1), (4000, 0), (8500, 4)]
    rows.append(series({"__name__": "m", "instance": "a"},
                       [(time, value, "float") for time, value in sparse]))
    rows.append(series({"__name__": "single", "instance": "a"}, [(8500, 17, "float")]))
    requests = []
    for expression, first, last, step in [
        ("rate(counter_total[5m])", 600_000, 1_200_000, 15_000),
        ("abs(rate(counter_total[5m]))", 600_000, 1_200_000, 15_000),
        ("avg_over_time(gauge[5m])", 600_000, 1_200_000, 15_000),
        ("abs(abs(avg_over_time(gauge[5m])))", 600_000, 1_200_000, 15_000),
        ("abs(rate(m[4s]))", 4000, 12_000, 2000),
        ("abs(rate(missing_total[4s]))", 4000, 12_000, 2000),
        ("abs(rate(single[4s]))", 4000, 12_000, 2000),
    ]:
        requests.append({"id": f"stream-{len(requests)}", "query": expression,
                         "profile": "server-default", "mode": "range", "start_ms": first,
                         "end_ms": last, "step_ms": step, "lookback_ms": 300_000,
                         "subquery_step_ms": 60_000})
    return {"id": "streaming", "dataset": {"schema_version": 1, "series": rows}, "requests": requests}


def qualify(oracle, binaries, output):
    sources = source_hashes()
    oracle = oracle.resolve(strict=True)
    if sha(oracle) != ORACLE_SHA256:
        raise ValueError("pinned query oracle hash differs")
    group = cases()
    task = Path(tempfile.mkdtemp(prefix="streaming-chain-", dir=directory(output)))
    for name in ("dataset", "requests"):
        (task / f"{name}.json").write_text(json.dumps(group[name]) + "\n")
    original = subprocess.run([oracle, task / "dataset.json", task / "requests.json"],
                              check=True, capture_output=True, timeout=600).stdout
    (task / "original.json").write_bytes(original)
    expected = json.loads(original)
    checked_original(expected, group["requests"])
    point_counts = [sum(len(row["points"]) for row in result["rows"])
                    for result in expected["results"]]
    if point_counts != [82, 82, 82, 82, 2, 0, 0]:
        raise ValueError(f"reference output counts changed: {point_counts}")
    if expected["results"][-1]["infos"]:
        raise ValueError("the reference reported a counter-name note for a one-sample window")
    contracts = [{"id": req["id"], "ordered": True, "exact_numeric": True} for req in group["requests"]]
    summary = {
        "oracle": ORACLE_SHA256,
        "sources": sources,
        "pointsPerRun": sum(point_counts),
        "runs": [],
    }
    for index, binary in enumerate(binaries):
        binary = binary.resolve(strict=True)
        digest = sha(binary)
        for page_size in (1, 17, 1024):
            packets = [{"op": "dataset", "dataset_id": group["id"], "page_size": page_size,
                        "dataset": dataset_hex(group["dataset"])}]
            packets.extend(request_hex(req, group["id"]) | {"evaluator": "streaming"}
                           for req in group["requests"])
            encoded = "".join(json.dumps(p) + "\n" for p in packets).encode()
            raw = subprocess.run([binary], input=encoded, capture_output=True, check=True, timeout=600).stdout
            (task / f"candidate-{index}-{page_size}.jsonl").write_bytes(raw)
            responses = [json.loads(s) for s in raw.splitlines()]
            actual = checked_candidate_packets(responses, [group])
            fetched = [response["observations"]["samples_fetched"] for response in responses[1:]]
            # Two dense series each cover 900 seconds. The sparse interval excludes its point at zero.
            if fetched != [1800, 1800, 1800, 1800, 6, 0, 1]:
                raise ValueError(f"source positions per query changed: {fetched}; evidence in {task}")
            report = compare(expected, actual, contracts)
            if not report["bitwise_pass"]:
                raise ValueError(f"{binary.name} page size {page_size}: {report}; evidence in {task}")
            summary["runs"].append({"binary": digest, "profile": binary.parent.name,
                                    "pageSize": page_size, "queries": report["evaluated"],
                                    "fetched": fetched})
        if sha(binary) != digest:
            raise ValueError(f"query fixture changed during the comparison: {binary}")
    if source_hashes() != sources or sha(oracle) != ORACLE_SHA256:
        raise ValueError("source or reference executable changed during the comparison")
    (task / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    print(json.dumps({"directory": str(task), **summary}))


if __name__ == "__main__":
    args = argparse.ArgumentParser(description=__doc__)
    args.add_argument("--oracle", type=Path, required=True)
    args.add_argument("--binary", type=Path, nargs="+", required=True)
    args.add_argument("--output", type=Path, required=True, help="existing directory for raw evidence")
    options = args.parse_args()
    qualify(options.oracle, options.binary, options.output)
