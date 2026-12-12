#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Compare label identities at stored, computed, and pointwise node boundaries."""

import argparse
import json
from pathlib import Path
import subprocess
import tempfile

from build import directory
from info_calls import ORACLE_SHA256, checked_original, sha
from info_cases import series
from query import checked_candidate_ids, dataset_hex, qualify_outputs, request_hex


PAGES = (1, 17, 1024)
PROFILES = ("server-default", "upstream-tests")
SCOPE = "streaming evaluator does not cover this expression"
SELECTOR = "streaming selector output keys require a productive merger"
WINDOW = "streaming output has overlapping label keys"
GROUP = "streaming groups have overlapping output labels"


def fixtures():
    groups, guards = [], {}

    def add_group(name, labels, kind, shapes, times):
        rows = [series(fields, [(time * 1000, (i + 1) * time, kind) for time in ticks])
                for i, (fields, ticks) in enumerate(zip(labels, times, strict=True))]
        requests = []
        for profile in PROFILES:
            for shape, expression, clock, guard, moving_window in shapes:
                ident = f"{name}/{shape}/{profile}"
                requests.append({
                    "id": ident, "query": expression, "profile": profile, "lookback_ms": 500,
                    "mode": "instant" if clock == "instant" else "range",
                    "time_ms": 4000, "start_ms": 4000, "end_ms": 6000, "step_ms": 1000,
                })
                # Each allowance is confined to a named expression boundary and parser profile.
                guards[ident] = SCOPE if moving_window and profile == "upstream-tests" else guard
        groups.append({"id": name, "dataset": {"schema_version": 1, "series": rows}, "requests": requests})

    dense = (range(1, 7), range(1, 7))
    for shared_job in (False, True):
        labels = [{"__name__": "m_total", "__type__": "counter", "__unit__": unit,
                   "job": "one" if shared_job else unit} for unit in ("bytes", "seconds")]
        selector = SELECTOR if shared_job else None
        window = WINDOW if shared_job else None
        grouped = "sum by (job) (rate(m_total[2s]))"
        add_group("same-job" if shared_job else "distinct-jobs", labels, "float", [
            ("selector", "m_total", "moving", None, False),
            ("matrix", "m_total[2s]", "instant", None, False),
            ("map", "abs(m_total)", "instant", selector, False),
            ("scalar-filter", "m_total > 0", "instant", None, False),
            ("scalar-arithmetic", "m_total * 2", "instant", selector, False),
            ("fixed-map", "abs(m_total @ 4)", "fixed", selector, False),
            ("stored-window", "avg_over_time(m_total[2s])", "instant", window, False),
            ("fixed-window-map", "abs(sum_over_time(m_total[2s] @ 4))", "fixed", window, False),
            ("moving-window", "avg_over_time(m_total[2s])", "moving", window, False),
            ("moving-map", "abs(last_over_time(m_total[2s]))", "moving", window, False),
            ("group", grouped, "moving", window, True),
            ("subquery", f"avg_over_time(({grouped})[2s:1s])", "moving", window, True),
            ("selector-subquery", "avg_over_time(m_total[2s:1s])", "moving", SCOPE, True),
            ("map-subquery", "avg_over_time((abs(m_total))[2s:1s])", "moving", SCOPE, True),
            ("scalar-subquery", "avg_over_time((m_total * 2)[2s:1s])", "moving", SCOPE, True),
            ("window-subquery", "avg_over_time((last_over_time(m_total[2s]))[2s:1s])", "moving", SCOPE, True),
        ], dense)

    # Both contributors infer the same absence labels. Only the gaps in their union produce a row.
    add_group("absence-gaps", [{"__name__": "m_total", "__unit__": unit, "job": "one"}
                               for unit in ("bytes", "seconds")], "float", [
        ("selector", 'absent(m_total{job="one"})', "moving", None, False),
        ("window", 'absent_over_time(m_total{job="one"}[2s])', "moving", None, False),
    ], ((1, 6), (2, 3)))

    names = '{__name__=~"a|b"}'
    for equal_after_removal in (False, True):
        labels = [{"__name__": metric, "job": "same" if equal_after_removal else metric}
                  for metric in ("a", "b")]
        guard = SELECTOR if equal_after_removal else None
        add_group(
            "name-only" if equal_after_removal else "distinct-names-and-jobs",
            labels,
            "float_histogram",
            [
                ("histogram-header", f"histogram_count({names})", "instant", guard, False),
                ("nested", f"abs(histogram_count({names}))", "instant", guard, False),
                ("nested-trim", f"abs(histogram_count({names} >/ 2))", "instant", guard, False),
                ("filtered-header", f"histogram_count({names} > 0)", "instant", guard, False),
                ("fixed-nested", f"abs(histogram_count({names} @ 4))", "fixed", guard, False),
            ],
            dense,
        )

    # Aggregation keeps the requested type label. The outer range function removes it.
    for timing, ticks in [("together", dense), ("apart", ((1, 2), (5, 6))), ("one-empty", ((), range(1, 7)))]:
        for common in (False, True):
            labels = [{"__name__": "m_total", "__type__": ty, "job": "one" if common else ty}
                      for ty in ("counter", "gauge")]
            grouped = "sum by (__type__, job) (last_over_time(m_total[2s]))"
            add_group(f"outer-{timing}-{'same' if common else 'distinct'}", labels, "float", [
                ("kept-input-labels", "last_over_time(m_total[2s])", "moving", None, True),
                ("direct-group", grouped, "moving", None, True),
                ("computed-window", f"avg_over_time(({grouped})[2s:1s])", "moving",
                 GROUP if common else None, True),
            ], ticks)
    return groups, guards


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2, allow_nan=False) + "\n")


def reference(oracle, group, task):
    name = group["id"]
    dataset, requests = (task / f"{name}-{key}.json" for key in ("dataset", "requests"))
    write_json(dataset, group["dataset"])
    write_json(requests, group["requests"])
    run = subprocess.run([oracle, dataset, requests], capture_output=True, timeout=600, check=True)
    (task / f"{name}-reference.json").write_bytes(run.stdout)
    (task / f"{name}-reference.stderr").write_bytes(run.stderr)
    document = json.loads(run.stdout)
    checked_original(document, group["requests"])
    return [{"request": req, "result": result, "source_command": {"ordered": False}, "exact_numeric": True}
            for req, result in zip(group["requests"], document["results"], strict=True)]


def compare_cell(binary, stem, streaming, page, entries, groups, guards, task):
    packets = []
    for group in groups:
        packets.append({"op": "dataset", "dataset_id": group["id"],
                        "dataset": dataset_hex(group["dataset"]), "page_size": page})
        for request in group["requests"]:
            packet = request_hex(request, group["id"])
            if streaming:
                packet["evaluator"] = "streaming"
            packets.append(packet)
    data = "".join(json.dumps(packet) + "\n" for packet in packets).encode()
    run = subprocess.run([binary], input=data, capture_output=True, timeout=600, check=True)
    (task / f"{stem}.input.jsonl").write_bytes(data)
    (task / f"{stem}.jsonl").write_bytes(run.stdout)
    (task / f"{stem}.stderr").write_bytes(run.stderr)
    rows = checked_candidate_ids([json.loads(s) for s in run.stdout.splitlines()], groups, stem)
    report, actual = qualify_outputs(entries, rows)
    unexpected = {}
    for row in rows:
        if "unsupported" in row:
            reason = bytes.fromhex(row["unsupported"]).decode()
            observed = row["observations"]
            effects = {k: observed[k] for k in ("pages", "samples_fetched", "output_samples")}
            if (not streaming or reason != guards[row["id"]] or any(effects.values())
                    or (reason == SCOPE and observed["provider_calls"])):
                unexpected[row["id"]] = {
                    "reason": reason,
                    "effects": effects,
                    "provider_calls": observed["provider_calls"],
                }
    passed = report["completed_semantic_pass"] and not report["bitwise_differences"] and not unexpected
    report.update(passed_cell=passed, unexpected_declines=unexpected, binary_sha256=sha(binary),
                  input_sha256=sha(task / f"{stem}.input.jsonl"), output_sha256=sha(task / f"{stem}.jsonl"))
    write_json(task / f"{stem}-report.json", report)
    return {
        "passed": passed,
        "completed": len(actual),
        "open": len(report["open"]),
        "semantic_failures": len(report["semantic_failures"]),
        "bit_differences": len(report["bitwise_differences"]),
        "unexpected_declines": len(unexpected),
        "report_sha256": sha(task / f"{stem}-report.json"),
    }


def qualify(oracle, binaries, output):
    if sha(oracle) != ORACLE_SHA256:
        raise ValueError("pinned query oracle hash differs")
    task = Path(tempfile.mkdtemp(prefix="streaming-identity-", dir=directory(output)))
    groups, guards = fixtures()
    entries = [entry for group in groups for entry in reference(oracle, group, task)]
    runs = {}
    for index, binary in enumerate(binaries):
        for streaming in (False, True):
            for page in PAGES:
                stem = f"{index}-{'streaming' if streaming else 'current'}-{page}"
                runs[stem] = compare_cell(binary, stem, streaming, page, entries, groups, guards, task)
    success = all(row["passed"] for row in runs.values())
    write_json(task / "summary.json", {"oracle_sha256": ORACLE_SHA256, "generator_sha256": sha(Path(__file__)),
               "requests": len(entries), "groups": len(groups), "runs": runs, "passed": success})
    print(json.dumps({"evidence": str(task), "passed": success, "requests": len(entries)}))
    return not success


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--oracle", type=Path, required=True)
    cli.add_argument("--binary", type=Path, nargs="+", required=True)
    cli.add_argument("--output", type=Path, required=True, help="existing directory for raw evidence")
    args = cli.parse_args()
    raise SystemExit(qualify(args.oracle, args.binary, args.output))
