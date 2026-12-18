#!/usr/bin/env python3
"""Check (or with --write, regenerate) immutable histogram bounds from a strictly verified pinned Go capture."""
import argparse
from pathlib import Path

from build import directory, generated_rust, scratch_root
from histogram_reference import COMMIT, load
from verdict import Verdict


def generate(capture, *, output, write=False):
    data, _ = load(capture)
    table = next(case["actual"] for case in data["cases"]
                 if case["id"] == "supplement:exponential-bound-table")
    lines = ["// SPDX-License-Identifier: GPL-3.0-or-later",
             "// Generated from Prometheus model/histogram/generic.go; see NOTICE.",
             f"// Source commit: {COMMIT}",
             "// Reproduce with tests/promql-conformance/histogram_bounds.py --capture <verified-capture>.",
             "#[rustfmt::skip]",
             "pub(super) const EXPONENTIAL_BOUNDS: [&[u64]; 9] = ["]
    for schema, values in enumerate(table):
        lines.extend([f"    // Schema {schema}.", "    &["])
        for offset in range(0, len(values), 4):
            lines.append("        " + ", ".join("0x" + value for value in values[offset:offset + 4]) + ",")
        lines.append("    ],")
    lines.append("];\n")
    root = directory(Path(__file__).resolve().parent.parent.parent)
    return generated_rust({directory(root / "src") / "histogram_bounds_table.rs": "\n".join(lines)}, write, output)


def check(capture, *, output):
    """The committed table equals the one generated from a histogram capture; a failing id names a file."""
    current = generate(capture, output=output)
    return Verdict(cases=len(current), failing=tuple(name for name, same in current.items() if not same))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--capture", required=True, help="verified histogram capture directory")
    parser.add_argument("--write", action="store_true", help="replace the committed table instead of checking it")
    args = parser.parse_args()
    raise SystemExit(0 if all(generate(args.capture, output=scratch_root(), write=args.write).values()) else 1)
