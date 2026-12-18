#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Join private qualification records to an HTTP transaction and emit its census input."""

import argparse
import hashlib
import json
import os
from collections import defaultdict
from pathlib import Path


def digest(rows):
    encoded = sorted(json.dumps(row, separators=(",", ":"), sort_keys=True) for row in rows)
    return hashlib.sha256("\n".join(encoded).encode()).hexdigest()


def request_records(log, transactions, *, census=None, tiers=()):
    wanted = set(transactions)
    if not wanted or len(wanted) != len(transactions) or None in wanted:
        raise ValueError("missing or reused HTTP transaction identity")
    footprints, plans, bases, streams, ends = {}, {}, {}, {}, {}
    with log.open() as source:
        for line in source:
            prefix, _, payload = line.partition(" ")
            if prefix not in ("PROMQL_FOOTPRINT", "PROMQL_PLAN", "PROMQL_BASIS", "PROMQL_FORWARD", "PROMQL_PLAN_END"):
                continue
            row = json.loads(payload)
            identity = row.pop("transaction")
            if identity not in wanted:
                continue
            if prefix == "PROMQL_PLAN":
                plans.setdefault(identity, []).append(row)
            elif prefix == "PROMQL_BASIS":
                bases.setdefault(identity, []).append(row)
            elif prefix == "PROMQL_FORWARD":
                streams.setdefault(identity, []).append(row)
            else:
                dest = footprints if prefix == "PROMQL_FOOTPRINT" else ends
                if identity in dest:
                    raise ValueError(f"duplicate terminal record for {identity}")
                dest[identity] = row
    if footprints.keys() != wanted:
        raise ValueError(f"{len(wanted - footprints.keys())} requests missing terminal footprints")

    intervals = set()
    for identity, fp in footprints.items():
        if (fp["valid"] is not True or fp["ownedPeak"] <= 0 or fp["combinedPeak"] < fp["ownedPeak"]
                or fp["ownedFinal"] or fp["pinnedFinal"]):
            raise ValueError(f"invalid terminal footprint for {identity}")
        selected, counters = plans.get(identity, []), bases.get(identity, [])
        forward = streams.get(identity, [])
        if not fp["planTrace"]:
            if selected or counters or forward or identity in ends or census is not None:
                raise ValueError("selected-series trace was disabled")
            continue
        if (len(selected) != fp["matchedSeries"] or
                ends.get(identity, {}).get("basisEvents") != len(counters)):
            raise ValueError(f"incomplete selection or counter-basis trace for {identity}")
        physical = {(s["host"], s["metric"]) for s in selected}
        if len(forward) != ends[identity].get("forwardStreams", 0):
            raise ValueError("incomplete forward stream trace")
        stream_keys = {(s["host"], s["metric"], s["start"], s["end"]) for s in forward}
        if len(stream_keys) != len(forward):
            raise ValueError("a physical forward stream was opened twice")
        for s in forward:
            if ((s["host"], s["metric"]) not in physical or not s["ordered"] or
                    (s["positions"] and not s["start"] <= s["first"] <= s["last"] <= s["end"])):
                raise ValueError("unordered or out-of-bounds forward delivery")
        fp["forwardStreams"] = len(forward)
        fp["forwardPositions"] = sum(s["positions"] for s in forward)
        if any((b["host"], b["metric"]) not in physical for b in counters):
            raise ValueError("counter basis has no matched physical series")
        fp["planSha256"] = digest(selected)
        # Physical handles can be released and reopened within a request.
        unique_bases = [dict(items) for items in {tuple(sorted(b.items())) for b in counters}]
        fp["counterBasisSha256"] = digest(unique_bases)
        fp["physicalSeries"] = len(physical)
        fp["selectorSitesWithMatches"] = len({s["site"] for s in selected})
        if census is not None:
            for row in selected:
                for _, first, last, _ in row["spans"]:
                    for tier in tiers:
                        intervals.add((row["metric"], tier, first, last))
    if census is not None:
        with os.fdopen(os.open(census, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "w") as output:
            for metric, tier, first, last in sorted(intervals):
                print(metric, tier, first, last, file=output)
    return footprints


def benchmark_requests(path):
    """Read the response header, case and deadline of each private benchmark attempt."""
    attempts = {}
    for line in path.read_text().splitlines():
        _, marker, fields = line.partition(" PROMQL_REQUEST ")
        if not marker:
            continue
        case, identity, status, deadline, attempt = fields.split()
        if attempt not in ("warmup", "timed", "extended", "work"):
            raise ValueError("unexpected benchmark attempt type")
        if identity in attempts or len(identity) != 32 or any(c not in "0123456789abcdef" for c in identity):
            raise ValueError("invalid or reused benchmark transaction")
        attempts[identity] = (case, int(status), deadline, attempt)
    if not attempts:
        raise ValueError("benchmark log has no measured HTTP headers")
    return attempts


def benchmark_summary(attempts, footprints):
    groups = defaultdict(list)
    for identity, key in attempts.items():
        groups[key].append(footprints[identity])
    return [{"case": case, "status": status, "timeout": timeout, "attempt": attempt, "requests": len(rows),
             "ownedPeakBytes": [min(r["ownedPeak"] for r in rows), max(r["ownedPeak"] for r in rows)],
             "combinedPeakBytes": [min(r["combinedPeak"] for r in rows), max(r["combinedPeak"] for r in rows)],
             "ownedPeakPhases": sorted({r["ownedPeakPhase"] for r in rows}),
             "combinedPeakPhases": sorted({r["combinedPeakPhase"] for r in rows}),
             "forwardStreams": max(r.get("forwardStreams", 0) for r in rows),
             "forwardPositions": max(r.get("forwardPositions", 0) for r in rows),
             "maximumPinnedBytes": max((r["pinnedPeak"] for r in rows if "pinnedPeak" in r), default=None),
             "maximumDistinctPages": max(r["maximumDistinctPages"] for r in rows)}
            for (case, status, timeout, attempt), rows in sorted(groups.items())]


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--log", type=Path, required=True)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--transaction", action="append")
    source.add_argument("--benchmark-log", type=Path, help="Go benchmark log including X-Transaction-ID records")
    parser.add_argument("--census", type=Path, help="New private input file for the native census")
    parser.add_argument("--tier", action="append", type=int, choices=range(5))
    args = parser.parse_args()
    if bool(args.tier) != bool(args.census):
        parser.error("use --census with at least one --tier")
    attempts = benchmark_requests(args.benchmark_log) if args.benchmark_log else None
    records = request_records(args.log, list(attempts) if attempts else args.transaction,
                              census=args.census, tiers=args.tier or ())
    print(json.dumps(benchmark_summary(attempts, records) if attempts else records, indent=2))
