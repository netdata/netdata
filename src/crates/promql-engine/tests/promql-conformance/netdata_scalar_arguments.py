#!/usr/bin/env python3
"""Cross scalar-argument positions with typed scalar-producing paths on pinned Go."""
import argparse
import gzip
import hashlib
import itertools
import json
from pathlib import Path
import tempfile

import reference_json
from info_calls import ORACLE_SHA256
from netdata_composition import execute
from netdata_nesting import AGGREGATES, aggregate, call, functions
from query import numeric_contracts, qualify_outputs
from streaming_identity_calls import reference


VECTOR = 'fixture_http{netdata_dimension_id="gauge"}'
MATRIX = VECTOR + "[4s]"
ARITHMETIC = "+ - * / % ^ atan2".split()
COMPARISONS = "== != < <= > >=".split()
TRIMS = [">/", "</"]
CONSUMER = "{operand}"


def positions():
    for name, (types, _) in functions().items():
        if "Scalar" not in types:
            continue
        arguments = [{"Vector": VECTOR, "Matrix": MATRIX, "String": '"q"', "Scalar": "0.5"}[t]
                     for t in types]
        if name == "histogram_quantiles":
            # Between one and ten quantiles are allowed. Exercise every position at each width.
            for count in range(1, 11):
                for slot in range(count):
                    qs = [str((i + 1) / 12) for i in range(count)]
                    qs[slot] = CONSUMER
                    yield f"{name}-{count}-{slot + 1}", f'{name}({VECTOR}, "q", {", ".join(qs)})'
        else:
            for index, typ in enumerate(types):
                if typ == "Scalar":
                    args = arguments.copy()
                    args[index] = CONSUMER
                    yield f"{name}-{index + 1}", f'{name}({", ".join(args)})'
    for name in ("limitk", "limit_ratio", "topk", "bottomk", "quantile"):
        yield name, f"{name}({CONSUMER}, {VECTOR})"
    for op in ARITHMETIC + TRIMS + COMPARISONS + [op + " bool" for op in COMPARISONS]:
        for side, (left, right) in enumerate(((CONSUMER, VECTOR), (VECTOR, CONSUMER))):
            yield f"binary-{op}-{side}", f"({left}) {op} ({right})"


def scalar_wrappers():
    yield "paren", "({})"
    yield "negate", "-({})"
    yield "plus", "+({})"
    for name in ("min_of", "max_of"):
        yield name + "-left", name + "({}, 0.5)"
        yield name + "-right", name + "(0.5, {})"
    for op in ARITHMETIC + TRIMS + [op + " bool" for op in COMPARISONS]:
        yield op + "-left", "({}) " + op + " 0.5"
        yield op + "-right", "0.5 " + op + " ({})"


def forms(pilot=False):
    signatures = functions()
    leaves = {"number": "0.5", "duration": "500ms", "source": f"scalar({VECTOR})",
              "source-fixed": f"scalar({VECTOR} @ 5)", "empty": 'scalar(fixture_missing)',
              "multi": 'scalar(fixture_http)'}
    for name, (args, kind) in signatures.items():
        if not args and kind == "Scalar":
            leaves[name] = name + "()"
    yield from leaves.items()
    first = list(leaves.items())
    # Each edge varies one argument. Independently sourced siblings are separate controls.
    for depth in (2, 3):
        next_level = []
        for i, (name, pattern) in enumerate(scalar_wrappers()):
            children = first if not pilot else [first[i % len(first)]]
            for label, child in children:
                row = f"{name}/{label}", pattern.format(child)
                yield row
                next_level.append(row)
        first = next_level
    for basis, vector in (("disk", VECTOR), ("memory", "vector(time())")):
        matrix = MATRIX if basis == "disk" else "(vector(time()))[4s:1s]"
        yield f"vector/{basis}", f"scalar({vector})"
        for name, (args, kind) in signatures.items():
            if kind == "Vector":
                child = call(name, vector, matrix, signatures)
                yield f"convert/{basis}/{name}", f"scalar({child})"
        for name in AGGREGATES:
            yield f"convert/{basis}/{name}", f"scalar({aggregate(name, vector)})"
        for op in ARITHMETIC + TRIMS + COMPARISONS + ["and", "or", "unless"]:
            yield f"convert/{basis}/v{op}v", f"scalar(({vector}) {op} ({vector}))"
        for name, child in positions():
            if name.startswith("binary-"):
                yield (
                    f"convert/{basis}/{name}",
                    "scalar(" + child.replace(VECTOR, vector).replace(CONSUMER, "0.5") + ")",
                )
    yield "independent/sources", f"min_of(scalar({VECTOR}), scalar(fixture_missing))"


def requests(pilot):
    seen = set()
    for label, expression in forms(pilot):
        if expression in seen:
            continue
        seen.add(expression)
        for position, consumer in positions():
            for mode in ("instant", "range"):
                yield dict(id=f"{label}:{position}:{mode}", query=consumer.replace(CONSUMER, expression),
                           profile="upstream-tests", mode=mode, time_ms=5000, start_ms=4000,
                           end_ms=6000, step_ms=1000, lookback_ms=300000, subquery_step_ms=1000)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("oracle", type=Path)
    parser.add_argument("fixture", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--pilot", action="store_true", help="sample recursive edges for development")
    parser.add_argument("--batch-size", type=int, default=512)
    args = parser.parse_args()
    if args.batch_size <= 0:
        parser.error("--batch-size must be positive")
    args.oracle = args.oracle.resolve(strict=True)
    with args.oracle.open("rb") as binary:
        if hashlib.file_digest(binary, "sha256").hexdigest() != ORACLE_SHA256:
            raise ValueError("unrecognized pinned Go oracle")
    args.output.mkdir(mode=0o700, exist_ok=False)
    with gzip.open(reference_json.fixture_path("netdata-composition-capture.json.gz"), "rt") as source:
        data = json.load(source)["datasets"]["local"]
    counts = dict(required=0, matched=0, guard=0, mismatch=0, bits=0)
    roster = requests(args.pilot)
    with gzip.open(args.output / "differences.jsonl.gz", "wt") as failures:
        for index, chunk in enumerate(iter(lambda: tuple(itertools.islice(roster, args.batch_size)), ())):
            group = dict(id="local", dataset=data, requests=chunk)
            with tempfile.TemporaryDirectory(dir=args.output) as tmp:
                scratch = Path(tmp)
                entries = reference(args.oracle, group, scratch)
                numeric_contracts(entries, args.oracle, scratch)
                replies = execute(args.fixture, {"local": group}, 17)
                report, actual = qualify_outputs(entries, replies)
            flags = {i: "guard" for i in report["open"]}
            flags.update((i, "mismatch") for i in report["semantic_failures"])
            flags.update((d["id"], "bits") for d in report["bitwise_differences"] if d["id"] not in flags)
            for entry in entries:
                ident = entry["request"]["id"]
                reason = flags.get(ident)
                counts["required"] += 1
                counts[reason or "matched"] += 1
                if reason:
                    failures.write(
                        json.dumps(
                            dict(
                                id=ident,
                                query=entry["request"]["query"],
                                reason=reason,
                                expected=entry["result"],
                                actual=actual.get(ident),
                                open=report["open"].get(ident),
                            )
                        )
                        + "\n"
                    )
            if index % 20 == 0:
                print(counts, flush=True)
    (args.output / "counts.json").write_text(json.dumps(counts) + "\n")
    print(counts)
    return int(counts["matched"] != counts["required"])


if __name__ == "__main__":
    raise SystemExit(main())
