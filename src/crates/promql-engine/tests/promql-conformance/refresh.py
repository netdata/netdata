#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Make a stored reference or a generated file again from the pinned sources, and compare it with the stored one.

    refresh.py --list                      the names, with the file each one makes
    refresh.py NAME DIRECTORY              write the result into DIRECTORY; exit 0 when it equals the stored file
    refresh.py NAME --write                replace the stored file with the result

For nesting, equal means that every answer that decides the replay is equal; the unmodified oracle's answers vary
between captures and are counted. A file in the test data directory, and a DIRECTORY inside it, also need --testdata. This is the only way to rewrite
these files; no test runs it. It finds the pinned Go, the module cache, the oracle and the test data the way the
conformance run does, and it needs the same: run it from an environment where that run passes.
"""
import argparse
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from typing import Callable

HERE = Path(__file__).resolve().parent
CRATE = HERE.parents[1]


class _Options:
    """What the driver's Toolbox reads from pytest's configuration, for a run outside pytest."""
    promql_required = set()

    def getoption(self, name):
        return {"--promql-helpers": None, "--promql-keep": True, "usepdb": False}[name]


def inputs():
    """The pinned Go, Prometheus sources, oracle and test data, found as the conformance run finds them."""
    from conftest import Broken, Missing, Toolbox

    toolbox = Toolbox(_Options())
    toolbox.export_environment()
    found = {name: toolbox.find(name) for name in ("go", "testdata", "prometheus")}
    for name, value in found.items():
        if isinstance(value, (Missing, Broken)):
            raise SystemExit(f"{name}: {value.reason}")
    return found


def testdata(name):
    import reference_json

    return reference_json.fixture_path(name, for_capture=True)


# -- what each name makes: {stored file: bytes}, made in the work directory ------------------------------------

def ledger(capture_module, name, histogram_first=False):
    def make(found, work):
        import importlib

        target = work / name
        if histogram_first:
            import histogram_capture

            source = histogram_capture.capture(found["go"]["modcache"], output=work)
        else:
            source = found["go"]["modcache"]
        importlib.import_module(capture_module).capture(source, output=work, ledger_to=target)
        return {testdata(name): target.read_bytes()}

    return make


def generated(tables):
    def make(found, work):
        from build import formatted_rust

        return {target: formatted_rust(target.name, text, work) for target, text in tables(found, work).items()}

    return make


def histogram_bounds_tables(found, work):
    import histogram_bounds
    import histogram_capture

    return histogram_bounds.tables(histogram_capture.capture(found["go"]["modcache"], output=work))


def regex_tables(found, work):
    import regex_unicode

    return regex_unicode.tables(found["go"]["modcache"])


def api_limits(found, work):
    import api_limit_capture

    return {api_limit_capture.STORED: api_limit_capture.capture(found["prometheus"]["source"], output=work)}


def parser_cases(found, work):
    import gzip

    import parser_cases

    # Stored as reference_json.store writes it: the capture's bytes, gzip level 9, no timestamp.
    raw = parser_cases.capture(found["go"]["modcache"], output=work).read_bytes()
    return {testdata("parser-cases.json.gz"): gzip.compress(raw, compresslevel=9, mtime=0)}


def go_run(program, cwd, mod_cache, stdin=None):
    """The output of `go run program` with the pinned Go, offline; the module cache serves the oracle's module."""
    from build import scratch_root, tool_path

    env = os.environ.copy()
    env.update(GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off", GOWORK="off", GOFLAGS="-mod=readonly",
               GOMODCACHE=str(mod_cache), GOCACHE=str(scratch_root("go-build")))
    done = subprocess.run([tool_path("go", env), "run", str(program)], cwd=cwd, env=env, input=stdin,
                          capture_output=True, timeout=1800, check=False)
    if done.returncode:
        raise RuntimeError(f"go run {program.name} failed ({done.returncode}): {done.stderr.decode(errors='replace')}")
    return done.stdout


def literal_cases(found, work):
    stored = HERE / "literal-cases.json"
    # The requests are the stored cases' own inputs; the capture answers them again.
    requests = [{"id": case["id"], "input": case["input"]} for case in json.loads(stored.read_bytes())["cases"]]
    raw = go_run(HERE / "capture/literal_cases.go", HERE / "oracle", found["go"]["modcache"],
                 json.dumps(requests).encode())
    return {stored: (json.dumps(json.loads(raw), indent=2) + "\n").encode()}


def unicode_print_ranges(found, work):
    stored = CRATE / "src/frontend/unicode.rs"
    data = json.loads(go_run(HERE / "capture/go_tables.go", HERE / "capture", found["go"]["modcache"]))
    if (data["go_version"], data["unicode_version"]) != ("go1.27.1", "17.0.0"):
        raise ValueError("unexpected Go or Unicode version")
    # The function above the table is written by hand; only the table is generated.
    text, table = stored.read_text(), "const PRINT_RANGES: &[(u32, u32)] = &[\n"
    head = text[:text.index(table) + len(table)]
    return {stored: (head + "".join(f"    (0x{low:x}, 0x{high:x}),\n" for low, high in data["print_ranges"])
                     + "];\n").encode()}


def nesting(found, work):
    import netdata_nesting

    made = netdata_nesting.capture(found["prometheus"]["oracle"], found["go"]["go"], found["go"]["modcache"],
                                   output=work)
    return {testdata("netdata-nesting-capture.json.gz"): made}


def compare_nesting(stored, made):
    """Equal when every answer that decides the replay is equal; the unmodified oracle's answers are counted."""
    import netdata_nesting

    report = netdata_nesting.compare_captures(stored, made)
    lines = [f"  deciding answers (exact flag, insertion-order answer): {len(report['deciding'])} of {report['cases']} "
             f"differ{': ' + ', '.join(report['deciding'][:10]) if report['deciding'] else ''}",
             f"  unmodified-oracle answers: {len(report['raw'])} of {report['cases']} differ; they follow Go map "
             "order and vary between two captures of the same programs"]
    lines += [f"  {key}: {old} -> {new}" for key, (old, new) in report["fields"].items()]
    return report["equal"], lines


def print_constants(content):
    import gzip

    document = json.loads(gzip.decompress(content))
    print(f"netdata_nesting.ORACLE_SHA256 = \"{document['raw_executable']}\"\n"
          f"insertion_executable = {document['insertion_executable']} (stored in the capture only; it changes with "
          "every build and nothing checks it)")


@dataclass(frozen=True)
class Refresh:
    name: str
    make: Callable      # (inputs, work directory) -> {stored file: bytes}
    what: str
    testdata: bool = False  # the stored file is in the test data directory
    compare: Callable = None  # (stored bytes, made bytes) -> (equal, lines); default: byte for byte
    written: Callable = None  # (bytes written) -> None: what to change by hand with them


REFRESHES = [
    Refresh("histogram-ledger", ledger("histogram_capture", "histogram-original-inputs.json"),
            "the histogram capture's input ledger (test data)", testdata=True),
    Refresh("trim-ledger", ledger("trim_capture", "trim-original-inputs.json.gz"),
            "the trim capture's input ledger (test data)", testdata=True),
    Refresh("histogram-functions-ledger",
            ledger("histogram_functions_capture", "histogram-functions-original-inputs.json.gz"),
            "the histogram function capture's input ledger (test data)", testdata=True),
    Refresh("histogram-statistics-ledger",
            ledger("histogram_statistics_capture", "histogram-statistics-original-inputs.json.gz"),
            "the histogram statistic capture's input ledger (test data)", testdata=True),
    Refresh("numerical-ledger", ledger("numerical_capture", "numerical-original-inputs.json.gz", histogram_first=True),
            "the numerical capture's input ledger (test data)", testdata=True),
    Refresh("classic-ledger", ledger("classic_capture", "classic-original-inputs.json.gz"),
            "the classic capture's input ledger (test data)", testdata=True),
    Refresh("histogram-bounds", generated(histogram_bounds_tables), "src/histogram_bounds_table.rs"),
    Refresh("regex-tables", generated(regex_tables),
            "src/frontend/regex_unicode.rs and src/frontend/regex_normalization_data.rs"),
    Refresh("api-limits", api_limits, "tests/promql-conformance/api-limit-original.json"),
    Refresh("parser-cases", parser_cases, "parser-cases.json.gz (test data)", testdata=True),
    Refresh("literal-cases", literal_cases, "tests/promql-conformance/literal-cases.json"),
    Refresh("unicode-print-ranges", unicode_print_ranges, "the PRINT_RANGES table of src/frontend/unicode.rs"),
    Refresh("nesting", nesting, "netdata-nesting-capture.json.gz (test data); prints the digests it names",
            testdata=True, compare=compare_nesting, written=print_constants),
]
BY_NAME = {refresh.name: refresh for refresh in REFRESHES}


def inside(path, folder):
    return Path(path).resolve().is_relative_to(Path(folder).resolve())


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("name", nargs="?", choices=sorted(BY_NAME), metavar="NAME")
    parser.add_argument("directory", nargs="?", type=Path, help="write the result here and compare it")
    parser.add_argument("--list", action="store_true", help="list the names")
    parser.add_argument("--write", action="store_true", help="replace the stored file with the result")
    parser.add_argument("--testdata", action="store_true", help="allow writing into the test data directory")
    args = parser.parse_args()
    if args.list:
        for refresh in REFRESHES:
            print(f"{refresh.name:28} {refresh.what}")
        return 0
    if args.name is None or (args.directory is None) == (not args.write):
        parser.error("give NAME and either DIRECTORY or --write")
    if "PYTEST_CURRENT_TEST" in os.environ:
        parser.error("refresh.py does not run from a test")
    sys.path.insert(0, str(HERE))
    found = inputs()
    data = Path(found["testdata"]["directory"])
    if not args.testdata:
        if args.directory is not None and inside(args.directory, data):
            parser.error(f"{args.directory} is inside the test data directory {data}; add --testdata to write there")
        if args.write and BY_NAME[args.name].testdata:
            parser.error(f"{args.name} replaces a file in the test data directory {data}; add --testdata as well")
    if args.directory is not None:
        args.directory.mkdir(parents=True, exist_ok=True)
    from build import scratch_root

    with tempfile.TemporaryDirectory(prefix=f"refresh-{args.name}-", dir=scratch_root()) as work:
        made = BY_NAME[args.name].make(found, Path(work))
    if args.write and not args.testdata and any(inside(path, data) for path in made):
        raise SystemExit(f"{args.name} replaces a file in the test data directory; it must say so (Refresh.testdata)")
    refresh, same = BY_NAME[args.name], True
    for stored, content in made.items():
        old = stored.read_bytes() if stored.exists() else None
        identical = old == content
        equal, notes = (refresh.compare(old, content) if refresh.compare and old is not None and not identical
                        else (identical, []))
        same &= equal
        sizes = f"{len(content)} bytes, sha256 {hashlib.sha256(content).hexdigest()}"
        if old is not None and not identical:
            sizes += f"; stored: {len(old)} bytes, sha256 {hashlib.sha256(old).hexdigest()}"
        if args.write:
            if not identical:
                stored.write_bytes(content)
            print(f"{stored}: {'unchanged' if identical else 'written'} ({sizes})")
            if refresh.written and not identical:
                refresh.written(content)
        else:
            target = args.directory / stored.name
            target.write_bytes(content)
            verdict = "equals" if identical else "equals (see below)" if equal else "differs from"
            print(f"{target}: {verdict} {stored} ({sizes})")
        for line in notes:
            print(line)
    return 0 if same or args.write else 1


if __name__ == "__main__":
    raise SystemExit(main())
