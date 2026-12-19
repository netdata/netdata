#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Calibrate the frozen input-free HTTP control across alternating isolated Agent launches."""

import argparse
import hashlib
import json
import math
import os
import statistics
import tempfile
from pathlib import Path

from grafana.baseline import manifest
from live import qualify, request, request_footprints, target
from storage import REPO, safe_parent, sha256, source_binding


def observe(ready, samples):
    cohort = manifest(ready["base"])["cohorts"]["controls"]
    case = next(row for row in cohort["requests"] if row["id"] == "cheap-constant")
    start, end, step = (cohort[key] for key in ("start", "end", "step"))
    path = target("query_range", {"query": case["expression"], "timeout": f'{cohort["deadline"]}s',
                                  "start": start, "end": end, "step": step, "stats": "all", "options": "absolute"})
    expected = {"status": "success", "data": {"resultType": "matrix", "result": [
        {"metric": {}, "values": [[t, "1"] for t in range(start, end + 1, step)]}]}}
    times, transactions = [], []
    for sample in range(samples + 1):
        wire, body = request(ready["port"], path)
        response = json.loads(body)
        stats = response.get("data", {}).pop("stats", {})
        if wire["status"] != 200 or response != expected:
            raise RuntimeError(f"cheap-constant result or diagnostics differ on observation {sample}")
        selection = stats.get("netdata", {}).get("selection", {})
        if selection.get("contextsVisited") != 0 or selection.get("readersOpened") != 0:
            raise RuntimeError("the input-free control accessed the catalogue or had unavailable measurements")
        if sample:
            times.append(wire["wire_elapsed_ns"])
            transactions.append(wire["headers"].get("X-Transaction-ID"))
    binding = json.dumps([path, expected], sort_keys=True, separators=(",", ":")).encode()
    return {"case": case["id"], "input_and_result_sha256": hashlib.sha256(binding).hexdigest(),
            "samples_ns": times, "p95_ns": p95(times), "transactions": transactions}


def p95(values):
    return sorted(values)[math.ceil(0.95 * len(values)) - 1]


def harness_identity():
    files = ["calibrate.py", "live.py", "storage.py", "qualification.py", "grafana/baseline.py"]
    return source_binding() | {name: sha256(Path(__file__).parent / name) for name in files}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--compare-binary", type=Path, help="Defaults to the reference executable for A/A")
    parser.add_argument("--codec", choices=("array", "gorilla"), default="array")
    parser.add_argument("--observer-cost", action="store_true",
                        help="Use the same qualification build with the request observer off on A and on on B")
    args = parser.parse_args()
    if os.environ.get("PROMQL_QUALIFICATION_PLAN") == "1":
        parser.error("disable query-plan tracing for timing runs")
    binaries = {arm: path.resolve(strict=True) for arm, path in
                (("a", args.binary), ("b", args.compare_binary or args.binary))}
    hashes = {arm: sha256(path) for arm, path in binaries.items()}
    if args.observer_cost and (args.compare_binary is not None or os.environ.get("PROMQL_QUALIFICATION_FOOTPRINT")):
        parser.error(
            "--observer-cost controls the observer on one executable; omit --compare-binary and the environment "
            "override"
        )
    (REPO / ".tmp").mkdir(exist_ok=True)
    run = safe_parent(Path(tempfile.mkdtemp(prefix="aa-", dir=safe_parent(REPO / ".tmp"))))
    sources = harness_identity()
    receipt = {"mode": "observer-off/on" if args.observer_cost else "A/A" if hashes["a"] == hashes["b"] else "A/B",
               "binary_sha256": hashes, "sources": sources, "codec": args.codec,
               "rig": "freshly seeded loopback Agent per block, after standard HTTP qualification",
               "blocks_per_side": 4, "samples_per_block": 1000, "warmups_per_block": 1,
               "completed": False, "blocks": []}
    destination = run / "receipt.json"
    try:
        for pair in range(receipt["blocks_per_side"]):
            for arm in ("ab" if pair % 2 == 0 else "ba"):
                block = run / f"{pair + 1}{arm}"
                block.mkdir(mode=0o700)
                if args.observer_cost:
                    os.environ["PROMQL_QUALIFICATION_FOOTPRINT"] = "1" if arm == "b" else "0"
                item = qualify(binaries[arm], args.codec, block,
                               observe=lambda _, ready: observe(ready, receipt["samples_per_block"]))
                measured = item["measurements"]
                ids = measured.pop("transactions")
                if os.environ.get("PROMQL_QUALIFICATION_FOOTPRINT") == "1":
                    terminal = request_footprints(block / args.codec, ids)
                    measured["owned_peaks"] = sorted({row["ownedPeak"] for row in terminal.values()})
                    measured["combined_peaks"] = sorted({row["combinedPeak"] for row in terminal.values()})
                receipt["blocks"].append({"pair": pair + 1, "arm": arm, **measured})
                destination.write_text(json.dumps(receipt, indent=2) + "\n")
        if hashes != {arm: sha256(path) for arm, path in binaries.items()} or sources != harness_identity():
            raise RuntimeError("binary or source identity changed during calibration")
        blocks = receipt["blocks"]
        if len({item["input_and_result_sha256"] for item in blocks}) != 1:
            raise RuntimeError("calibration pair has different inputs or outputs")
        times = {arm: [ns for item in blocks if item["arm"] == arm for ns in item["samples_ns"]]
                 for arm in binaries}
        differences = []
        for pair in range(1, receipt["blocks_per_side"] + 1):
            values = {item["arm"]: item["p95_ns"] for item in blocks if item["pair"] == pair}
            differences.append(values["b"] - values["a"])
        receipt["summary"] = {"p95_ns": {arm: p95(values) for arm, values in times.items()},
                              "samples": {arm: len(values) for arm, values in times.items()},
                              "paired_block_p95_delta_ns": differences,
                              "paired_p95_delta_range_ns": [min(differences), max(differences)],
                              "pooled_p95_delta_ns": p95(times["b"]) - p95(times["a"]),
                              "median_paired_p95_delta_ns": statistics.median(differences)}
        receipt["completed"] = True
    finally:
        destination.write_text(json.dumps(receipt, indent=2) + "\n")
        print(f"receipt: {destination}", flush=True)


if __name__ == "__main__":
    main()
