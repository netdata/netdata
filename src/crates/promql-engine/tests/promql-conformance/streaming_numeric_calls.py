#!/usr/bin/env python3
"""Qualify typed streaming numeric windows against the pinned Prometheus query oracle."""

import argparse
import base64
import json
import subprocess
import tempfile
from dataclasses import dataclass
from pathlib import Path

from build import directory
from compare import compare, labels
from info_calls import ORACLE_SHA256, checked_original, sha
from info_cases import bits, series
from query import checked_candidate_ids, checked_candidate_packets, dataset_hex, request_hex
from streaming_chain_calls import CRATE, source_hashes


STALE = "7ff0000000000002"
PAGES = (1, 17, 1024)
PROFILES = ("server-default", "upstream-tests")
INVALID_QUANTILES = {"-1": float("-inf"), "2": float("inf"), "NaN": "7ff8000000000001"}


@dataclass(frozen=True)
class Outcome:
    points: tuple[tuple[int, str], ...] = ()
    warnings: tuple[str, ...] = ()
    infos: tuple[str, ...] = ()
    error: tuple[str, str, str] | None = None
    units: tuple[int, int] | None = None
    fetched: int | None = None
    extent: int = 0


def mixed_info(column):
    return ('PromQL info: ignored histograms in a range containing both floats and histograms '
            f'for metric name "mixed" (1:{column})',)


def factor_error(factor, parameter, value):
    return ("execution", "*errors.errorString",
            f"invalid {factor} factor. Expected: 0 < {parameter} < 1, got: {value}")


def cases():
    rows, requests, outcomes = [], [], {}

    def add_series(name, points):
        labels = {"__name__": name, "job": "worker", "__unit__": "s"}
        rows.append(series(labels, [(t * 1000, value, kind) for t, value, kind in points]))

    def floats(name, values):
        add_series(name, [(t, value, "float") for t, value in enumerate(values, 1)])

    def add(query, values=(), *, profiles=PROFILES, clock=(3000, 6000), **checks):
        start, end = clock
        outcome = Outcome(points=tuple((start + index * 1000, value if isinstance(value, str) else bits(value))
                                       for index, value in enumerate(values)), **checks)
        for profile in profiles:
            ident = f"numeric-{len(requests)}"
            requests.append({"id": ident, "query": query, "profile": profile, "mode": "range",
                             "start_ms": start, "end_ms": end, "step_ms": 1000})
            outcomes[ident] = outcome

    floats("line", (9, 11, 13, STALE))
    mixed = [(1, 1, "histogram"), (2, 11, "float"), (3, 2, "float_histogram"),
             (4, STALE, "float_histogram")]
    add_series("mixed", mixed)
    add_series("hist", mixed[:1])

    # Distinct and logical units come from (tick - 3s, tick]. Each live histogram weighs 11
    # units. The fixture reports fetched positions separately, including stale points and replays.
    for metric, units, fetched in (("line", (3, 6), 4), ("mixed", (23, 46), 4), ("hist", (11, 11), 1)):
        matrix = f"{metric}[3s]"
        for q, line_values in (
            ("0", (9, 11, 13)), (".25", (10, 11.5, 13)), (".5", (11, 12, 13)),
            (".75", (12, 12.5, 13)), ("1", (13, 13, 13)),
            *((q, (value,) * 3) for q, value in INVALID_QUANTILES.items()),
        ):
            values, warnings = (), ()
            if metric != "hist":
                values = line_values if metric == "line" else (INVALID_QUANTILES.get(q, 11),) * 2
                if q in INVALID_QUANTILES:
                    warnings = (f"PromQL warning: quantile value should be between 0 and 1, got {q} (1:20)",)
            add(f"quantile_over_time({q},{matrix})", values, units=units, warnings=warnings,
                infos=mixed_info(20) if metric == "mixed" else ())

        for query, values, column, experimental in (
            (f"deriv({matrix})", (2, 2), 7, False),
            (f"predict_linear({matrix},15)", (43, 45), 16, False),
            (f"predict_linear({matrix},-2)", (9, 11), 16, False),
            (f"mad_over_time({matrix})", (2, 1, 0), 15, True),
            (f"double_exponential_smoothing({matrix},.5,.5)", (13, 13), 30, True),
        ):
            mad = query.startswith("mad_over_time")
            add(query, values if metric == "line" else (0, 0) if metric == "mixed" and mad else (),
                profiles=PROFILES[1:] if experimental else PROFILES,
                infos=mixed_info(column) if metric == "mixed" else (),
                units=units, fetched=None if mad else fetched)
        add(f"double_exponential_smoothing({matrix},0,.5)", profiles=PROFILES[1:],
            error=factor_error("smoothing", "sf", "0.000000"), fetched=fetched)

    # Insertion-sized and larger original-bit tie cases. Both have four full visits.
    # The larger case requests one temporary u64 slot per original value.
    zeroes = (-1., -0., -0., -0., -0., -0., 0., 0., 0., 0., 1., 2., 3.)
    for count, nan in ((12, "fff8000000000015"), (13, "fff8000000000011")):
        floats(f"zero{count}", zeroes[:count])
        floats(f"nan{count}", [f"{0xfff0000000000010 + i:016x}" if i % 2 else i
                              for i in range(1, count + 1)])
        for kind, value in (("zero", -0.), ("nan", nan)):
            tick = count * 1000
            add(f"quantile_over_time(.25,{kind}{count}[{count}s])", (value,), clock=(tick, tick),
                units=(count, count), fetched=4 * count, extent=8 * count if count == 13 else 0)

    # The range end is off-grid. PredictLinear uses each emitted tick as its intercept clock.
    add("predict_linear(line[3s],15)", (44, 46), clock=(3500, 5200), units=(3, 5), fetched=4)
    floats("nonlinear", (3, 5, 4, 8))
    add("double_exponential_smoothing(nonlinear[4s],.5,.5)", (7.375, 5.5), profiles=PROFILES[1:],
        clock=(4000, 5500), units=(4, 7), fetched=4)
    add("abs(deriv(mixed[3s]))", profiles=PROFILES[:1], infos=mixed_info(11), units=(23, 46), fetched=4)
    add("abs(quantile_over_time(.75,line[3s]))", (12, 12.5, 13), profiles=PROFILES[:1], units=(3, 6))
    add("quantile_over_time(NaN,missing[3s])", units=(0, 0), fetched=0)
    floats("stale", (STALE,) * 4)
    add("double_exponential_smoothing(stale[3s],0,.5)", profiles=PROFILES[1:], units=(0, 0), fetched=4)
    add("double_exponential_smoothing(missing[3s],.5,1)", profiles=PROFILES[1:], units=(0, 0), fetched=0)
    add("double_exponential_smoothing(line[3s],.5,1)", profiles=PROFILES[1:], fetched=4,
        error=factor_error("trend", "tf", "1.000000"))
    add("double_exponential_smoothing(line[3s],-0,.5)", profiles=PROFILES[1:], fetched=4,
        error=factor_error("smoothing", "sf", "-0.000000"))
    for name, args in (("mad_over_time", "line[3s]"),
                       ("double_exponential_smoothing", "line[3s],.5,.5")):
        add(f"{name}({args})", profiles=PROFILES[:1],
            error=("construction", "parser.ParseErrors",
                   f'1:1: parse error: function "{name}" is not enabled'))
    return {"id": "streaming-numeric", "dataset": {"schema_version": 1, "series": rows},
            "requests": requests}, outcomes


def check_original(original, requests, outcomes):
    checked_original(original, requests)
    failures = {}
    for row in original["results"]:
        outcome = outcomes[row["id"]]
        kind = "error" if outcome.error else "matrix"
        points = tuple((point["time_ms"], point.get("float"))
                       for result in row["rows"] for point in result["points"])
        expected_labels = [((b"job", b"worker"),)] if outcome.points else []
        warnings, infos = (tuple(base64.b64decode(message).decode() for message in row[key])
                           for key in ("warnings", "infos"))
        error = row.get("error")
        observed_error = (error["phase"], error["type"], base64.b64decode(error["message"]).decode()) if error else None
        if (row["kind"], points, list(map(labels, row["rows"])), warnings, infos, observed_error) != (
                kind, outcome.points, expected_labels, outcome.warnings, outcome.infos, outcome.error):
            failures[row["id"]] = row
    return failures


def rechecked_sources():
    extra = ("src/derived_range.rs", "src/query_preparation.rs", "src/query_scopes.rs",
             "src/range_quantile_rank.rs", "src/statistics.rs", "src/fixture_temporary_storage.rs")
    return source_hashes() | {name: sha(CRATE / name) for name in extra}


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2) + "\n")


def compare_run(task, binary, group, outcomes, expected, contracts, index, page):
    stem = f"candidate-{index}-{page}"
    requests = group["requests"]
    packets = [{"op": "dataset", "dataset_id": group["id"], "page_size": page,
                "dataset": dataset_hex(group["dataset"])}]
    packets.extend(request_hex(request, group["id"]) | {"evaluator": "streaming"} for request in requests)
    inputs = "".join(json.dumps(packet) + "\n" for packet in packets).encode()
    (task / f"{stem}.input.jsonl").write_bytes(inputs)
    run = subprocess.run([binary], input=inputs, capture_output=True, timeout=600)
    (task / f"{stem}.jsonl").write_bytes(run.stdout)
    (task / f"{stem}.stderr").write_bytes(run.stderr)
    run.check_returncode()
    responses = [json.loads(line) for line in run.stdout.splitlines()]
    returned = checked_candidate_ids(responses, [group], "streaming numeric")
    declined = {row["id"]: bytes.fromhex(row["unsupported"]).decode(errors="replace")
                for row in returned if "unsupported" in row}
    complete = [request for request in requests if request["id"] not in declined]
    comparable = checked_candidate_packets([responses[0], *(row for row in returned if row["id"] not in declined)],
                                          [group | {"requests": complete}], "streaming numeric")
    report = compare(expected, comparable, contracts)
    fetched, faults = {}, {}
    for row in returned:
        ident = row["id"]
        outcome = outcomes[ident]
        observed = row.get("observations")
        if observed is None:
            if not outcome.error or outcome.error[0] != "construction":
                faults[ident] = "missing observations for query execution"
            continue
        fetched[ident] = observed["samples_fetched"]
        temporary = observed["temporary_storage"]
        expected_fetched, expected_extent = (0, 0) if ident in declined else (outcome.fetched, outcome.extent)
        if (expected_fetched is not None and fetched[ident] != expected_fetched
                or temporary["extent"]["peak"] != expected_extent
                or temporary["extent"]["current"] or temporary["stores"]["current"]
                or temporary["stores"]["peak"] != int(bool(expected_extent))
                or expected_extent and (temporary["written_bytes"] < expected_extent or not temporary["read_calls"])):
            faults[ident] = {"expected_fetched": expected_fetched, "actual_fetched": fetched[ident],
                             "expected_peak_extent": expected_extent, "temporary": temporary}
    report.update(declined=declined, observation_failures=faults, fetched=fetched)
    write_json(task / f"{stem}.report.json", report)
    return {"page_size": page, "compared": report["evaluated"],
            "passed": report["bitwise_pass"] and not faults, "declined": len(declined),
            "semantic_failures": len(report["semantic_failures"]),
            "bitwise_differences": len(report["bitwise_differences"]), "observation_failures": len(faults),
            "report": f"{stem}.report.json"}


def qualify(oracle, binaries, output):
    sources = rechecked_sources()
    oracle = oracle.resolve(strict=True)
    if sha(oracle) != ORACLE_SHA256:
        raise ValueError("pinned query oracle hash differs")
    group, outcomes = cases()
    task = Path(tempfile.mkdtemp(prefix="streaming-numeric-", dir=directory(output)))
    for name in ("dataset", "requests"):
        write_json(task / f"{name}.json", group[name])
    original = subprocess.run([oracle, task / "dataset.json", task / "requests.json"],
                              capture_output=True, timeout=600)
    (task / "original.json").write_bytes(original.stdout)
    (task / "original.stderr").write_bytes(original.stderr)
    original.check_returncode()
    expected = json.loads(original.stdout)
    failures = check_original(expected, group["requests"], outcomes)
    write_json(task / "original-hand-differences.json", failures)
    contracts = [{"id": req["id"], "ordered": True, "exact_numeric": True} for req in group["requests"]]
    summary = {"oracle": ORACLE_SHA256, "sources": sources, "cases": len(contracts),
               "float_points_per_run": sum(len(outcome.points) for outcome in outcomes.values()),
               "reference_failures": len(failures), "runs": [],
               "independent_units": {ident: {"distinct": outcome.units[0], "logical": outcome.units[1]}
                                     for ident, outcome in outcomes.items() if outcome.units is not None}}
    for index, binary in enumerate(binaries):
        binary = binary.resolve(strict=True)
        digest = sha(binary)
        for page in PAGES:
            run = compare_run(task, binary, group, outcomes, expected, contracts, index, page)
            summary["runs"].append(run | {"binary": digest, "profile": binary.parent.name})
        if sha(binary) != digest:
            raise ValueError(f"query fixture changed during the comparison: {binary}")
    if rechecked_sources() != sources or sha(oracle) != ORACLE_SHA256:
        raise ValueError("source or reference executable changed during the comparison")
    summary["artifacts"] = {path.name: sha(path) for path in sorted(task.iterdir())}
    write_json(task / "summary.json", summary)
    print(json.dumps({"directory": str(task), "cases": summary["cases"], "runs": summary["runs"],
                      "reference_failures": summary["reference_failures"]}))
    return bool(failures) or not all(run["passed"] for run in summary["runs"])


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--oracle", type=Path, required=True)
    parser.add_argument("--binary", type=Path, nargs="+", required=True)
    parser.add_argument("--output", type=Path, required=True, help="existing directory for raw evidence")
    args = parser.parse_args()
    raise SystemExit(qualify(args.oracle, args.binary, args.output))
