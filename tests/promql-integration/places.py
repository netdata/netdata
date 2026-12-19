# SPDX-License-Identifier: GPL-3.0-or-later
"""Where the Agent-side checks find files: every module of this directory finds another file through these names.

The engine's conformance harness has a module named `layout`; this one has another name, so that both can be
imported in one process.
"""
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent          # tests/promql-integration
GRAFANA = ROOT / "grafana"                      # dashboards, their generator and its tests
REPOSITORY = ROOT.parents[1]
SCRATCH = REPOSITORY / ".tmp"                   # ignored by Git; the default place of every run's directory
# The engine's conformance harness. Only grafana/test_workloads.py uses it, through the harness's own layout module.
HARNESS = REPOSITORY / "src/crates/promql-engine/tests/promql-conformance"
# Cargo's dev-profile output of the workspace, where the engine's helper programs are built.
DEV_HELPERS = REPOSITORY / "src/crates/target/debug"
PYTHON = (ROOT, GRAFANA)                        # every directory of importable modules


def importable():
    """Put this directory's module directories on sys.path; module names are unique across them."""
    for folder in reversed(PYTHON):
        if str(folder) not in sys.path:
            sys.path.insert(0, str(folder))


def python_files():
    """Every Python file of this directory, in the directories of PYTHON."""
    return sorted(path for folder in PYTHON for path in folder.glob("*.py"))
