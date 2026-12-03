#!/usr/bin/env python3
"""Compare the explicitly selected streaming evaluator with the pinned Prometheus query oracle."""
import argparse
import json
import struct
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
           "src/streaming/query.rs", "src/streaming/group.rs", "src/streaming/subquery.rs", "src/aggregation.rs",
           "src/range_rolling.rs", "src/range_reduce.rs", "src/float_functions.rs", "src/evaluator.rs", "src/execution.rs",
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


FLOAT_MAPS = (
    "abs ceil floor exp sqrt ln log2 log10 sin cos tan asin acos atan sinh cosh tanh asinh acosh atanh "
    "rad deg sgn round days_in_month day_of_month day_of_week day_of_year hour minute month year"
).split()
NUMERIC_FOLDS = ("sum_over_time", "avg_over_time", "stdvar_over_time", "stddev_over_time")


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
    # Reordering these providers by instance changes the low bit of each aggregate.
    rates = ("3ed8000000000000", "4190000000000001", "3e3fffffffffffff")
    extremes = (sys.float_info.max, sys.float_info.max / 2, -sys.float_info.max)
    for i, instance in enumerate(("m", "z", "a")):
        rate, = struct.unpack(">d", bytes.fromhex(rates[i]))
        labels = {"instance": instance, "job": b"\xff\0"}
        extra = [(2000, rate, "float"), (2500, 0, "float"), (3000, 1, "float")] if i == 0 else []
        rows.append(series(labels | {"__name__": "order_total"},
                           [(500, rate / 2, "float"), (1000, rate, "float"), *extra]))
        rows.append(series(labels | {"__name__": "order_value"},
                           [(1000, extremes[i], "float")]))
    rows.append(series({"__name__": "order_total", "instance": "b", "job": "second"},
                       [(1500, 1, "float"), (2000, 2, "float")]))
    # Each productive two-second rate uses two levels a second apart. The inner tick at six seconds is empty.
    clock = [(1000, 2), (2000, 4), (3000, 4), (4000, 8), (6000, 7),
             (7000, 8), (8000, 16), (9000, 14), (10000, 28), (11000, 100), (12000, 200)]
    for name, instance, data in [
        ("clock_total", "a", clock),
        ("clock_total", "b", [(3000, 2), (4000, 4), (6000, "7ff0000000000002"), (7000, 2), (8000, 4)]),
        ("clock", "a", clock[:2]),
    ]:
        rows.append(series({"__name__": name, "job": "worker", "instance": instance},
                           [(time, value, "float") for time, value in data]))
    numeric = [(1, 1e16), (2, 1.), (3, -1e16),
               (5, 1e9 + .125), (6, 1e9 + .25), (7, 1e9 + .375),
               (9, float("inf")), (10, "7ff8000000000035"), (11, float("-inf")),
               (12, "7ff0000000000002"), (13, -0.)]
    rows.append(series({"__name__": "numeric", "job": "worker"},
                       [(t * 1000, v, "float") for t, v in numeric]))
    map_values = [-1.5, -.5, -0., .5, 1.5, float("inf"), float("-inf"), "7ff8000000000042", 951782400.]
    rows.append(series({"__name__": "map_probe"},
                       [(i * 1000, v, "float") for i, v in enumerate(map_values, 1)]))
    nested = "avg_over_time((sum by (job) (rate(%s[2s])))[4s:2s])"
    requests = []
    for expression, first, last, step in [
        ("rate(counter_total[5m])", 600_000, 1_200_000, 15_000),
        ("abs(rate(counter_total[5m]))", 600_000, 1_200_000, 15_000),
        ("avg_over_time(gauge[5m])", 600_000, 1_200_000, 15_000),
        ("abs(abs(avg_over_time(gauge[5m])))", 600_000, 1_200_000, 15_000),
        ("abs(rate(m[4s]))", 4000, 12_000, 2000),
        ("abs(rate(missing_total[4s]))", 4000, 12_000, 2000),
        ("abs(rate(single[4s]))", 4000, 12_000, 2000),
        ("sum by (job) (rate(counter_total[5m]))", 600_000, 1_200_000, 15_000),
        ("avg by (job) (avg_over_time(gauge[5m]))", 600_000, 1_200_000, 15_000),
        ("sum by (job) (rate(order_total[1s]))", 1000, 3000, 1000),
        ("avg by (job) (avg_over_time(order_value[1s]))", 1000, 3000, 1000),
        ("sum by (job) (rate(m[4s]))", 4000, 12_000, 2000),
        (nested % "clock_total", 5000, 12_000, 3000),
        (nested % "clock_total", 8000, 12_000, 3000),
        (nested % "clock", 5000, 12_000, 3000),
        (nested % "clock", 8000, 12_000, 3000),
        *((f"{name}(numeric[3s])", 3000, 15_000, 2000) for name in NUMERIC_FOLDS),
        *((f"{name}(avg_over_time(map_probe[1s]))", 1000, 9000, 1000) for name in FLOAT_MAPS),
        ("sum by (job) (ceil(sqrt(abs(sum_over_time(numeric[3s])))))", 3000, 15_000, 2000),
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
    chain_counts = [82, 82, 82, 82, 2, 0, 0, 41, 41, 3, 1, 2, 3, 2, 1, 0]
    function_counts = [7] * len(NUMERIC_FOLDS) + [9] * len(FLOAT_MAPS) + [7]
    if point_counts != chain_counts + function_counts:
        raise ValueError(f"reference output counts changed: {point_counts}")
    if expected["results"][6]["infos"]:
        raise ValueError("the reference reported a counter-name note for a one-sample window")
    for index, expected_bits in [(9, "4190000000000181"), (10, "7fc5555555555553")]:
        values = [p["float"] for row in expected["results"][index]["rows"]
                  for p in row["points"] if p["time_ms"] == 1000]
        if values != [expected_bits]:
            raise ValueError(f"group contributor order at tick 1000 changed: {values}")
    for index, values in ((12, [4., 10., 12.]), (13, [10., 12.])):
        row, = expected["results"][index]["rows"]
        if [p["float"] for p in row["points"]] != [struct.pack(">d", v).hex() for v in values]:
            raise ValueError(f"subquery membership changed at {index}")
    if len(expected["results"][14]["infos"]) != 1 or expected["results"][15]["infos"]:
        raise ValueError("the cropped subquery must exclude the only productive non-counter rate")
    by_query = {req["query"]: result for req, result in zip(group["requests"], expected["results"], strict=True)}
    for expression, tick, wanted in [
        ("sum_over_time(numeric[3s])", 3000, 1.),
        ("stdvar_over_time(numeric[3s])", 7000, 1. / 96.),
        ("round(avg_over_time(map_probe[1s]))", 1000, -1.),
        ("round(avg_over_time(map_probe[1s]))", 2000, 0.),
        ("round(avg_over_time(map_probe[1s]))", 4000, 1.),
    ]:
        row, = by_query[expression]["rows"]
        point, = (p for p in row["points"] if p["time_ms"] == tick)
        if point["float"] != struct.pack(">d", wanted).hex():
            raise ValueError(f"{expression} at {tick} disagrees with the fixture arithmetic")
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
            chain_reads = [1800, 1800, 1800, 1800, 6, 0, 1, 1800, 1800, 11, 3, 6, 14, 8, 2, 0]
            function_reads = [11] * len(NUMERIC_FOLDS) + [9] * len(FLOAT_MAPS) + [11]
            if fetched != chain_reads + function_reads:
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
