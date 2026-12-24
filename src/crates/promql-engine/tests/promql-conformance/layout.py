# SPDX-License-Identifier: GPL-3.0-or-later
"""Where the harness's files are: every module finds another harness file through these names."""
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent   # tests/promql-conformance
CRATE = ROOT.parents[1]                  # src/crates/promql-engine
WORKSPACE = CRATE.parent                 # src/crates: Cargo's workspace and its target/
GO_COMPAT = WORKSPACE / "go-compat"      # the crates that reproduce Go, which the engine uses
REGEX_CRATE = GO_COMPAT / "go-regex"     # its regexes and label matchers
AGENT_CRATE = WORKSPACE / "netdata-promql"  # the HTTP API over the engine: the library that the Agent links
SOURCES = (CRATE / "src", AGENT_CRATE / "src", GO_COMPAT)  # the sources of the helper programs
REPOSITORY = WORKSPACE.parents[1]
ORACLE = ROOT / "oracle"                 # the oracle's Go module
GO_CAPTURE = ROOT / "capture"            # Go programs, test overlays and templates the captures use
DATA = ROOT / "data"                     # stored references and input ledgers read by path
CASES = ROOT / "cases"                   # case generators, imported by module name
PYTHON = tuple(dict.fromkeys((ROOT, CASES)))  # every directory of importable harness modules


def importable():
    """Put the harness's module directories on sys.path; their order does not matter, as module names are unique."""
    for folder in reversed(PYTHON):
        if str(folder) not in sys.path:
            sys.path.insert(0, str(folder))


def python_files():
    """Every harness module, in the directories of PYTHON."""
    return sorted(path for folder in PYTHON for path in folder.glob("*.py"))
