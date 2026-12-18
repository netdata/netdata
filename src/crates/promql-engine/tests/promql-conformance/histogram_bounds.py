"""Check immutable histogram bounds against a strictly verified pinned Go capture (refresh.py regenerates them)."""
from pathlib import Path

from build import directory, generated_rust
from histogram_reference import COMMIT, load
from verdict import Verdict


def tables(capture):
    """The generated table's text, by the committed file it belongs in."""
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
    return {directory(root / "src") / "histogram_bounds_table.rs": "\n".join(lines)}


def check(capture, *, output):
    """The committed table equals the one generated from a histogram capture; a failing id names a file."""
    current = generated_rust(tables(capture), output)
    return Verdict(cases=len(current), failing=tuple(name for name, same in current.items() if not same))

