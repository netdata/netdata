#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Make a stored reference or a generated file again from the pinned sources, and compare it with the stored one.

    refresh.py --list                      the names, the files each one makes and its rule for "equal"
    refresh.py NAME DIRECTORY              write the result into DIRECTORY; exit 0 when it is equal to the stored file
    refresh.py NAME --write                replace the stored file with the result

Equal means byte for byte, unless --list names another rule for the mode. DIRECTORY must not be inside this
directory, src/, go-compat/ or the test data directory, and must not already hold a file the mode makes. --write
replaces every file of a mode or none; a file in the test data directory also needs --testdata, and then the line
it prints for testdata.sha256. This is the only way to rewrite these files; no test runs it. It finds the pinned Go,
the module cache, the oracle and the test data the way the conformance run does, and it needs the same: run it from
an environment where that run passes.
"""
import argparse
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile
from typing import Callable

import layout

DIGESTS = layout.ROOT / "testdata.sha256"
TESTDATA = "testdata:"  # prefix of a stored file's name in the test data directory


class _Options:
    """What the driver's Toolbox reads from pytest's configuration, for a run outside pytest."""
    promql_required = set()

    def __init__(self, helpers):
        self.options = {"--promql-helpers": helpers, "--promql-keep": True, "usepdb": False}

    def getoption(self, name):
        return self.options[name]


def inputs(*names, helpers=None):
    """The named inputs of the conformance run, found as it finds them; `helpers` is its --promql-helpers."""
    from conftest import Broken, Missing, Toolbox

    toolbox = Toolbox(_Options(helpers))
    toolbox.export_environment()
    found = {name: toolbox.find(name) for name in names}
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
    stored = layout.DATA / "literal-cases.json"
    # The requests are the stored cases' own inputs; the capture answers them again.
    requests = [{"id": case["id"], "input": case["input"]} for case in json.loads(stored.read_bytes())["cases"]]
    raw = go_run(layout.GO_CAPTURE / "literal_cases.go", layout.ORACLE, found["go"]["modcache"],
                 json.dumps(requests).encode())
    return {stored: (json.dumps(json.loads(raw), indent=2) + "\n").encode()}


def unicode_print_ranges(found, work):
    stored = layout.REGEX_CRATE / "src/printable.rs"
    data = json.loads(go_run(layout.GO_CAPTURE / "go_tables.go", layout.GO_CAPTURE, found["go"]["modcache"]))
    if (data["go_version"], data["unicode_version"]) != ("go1.27.1", "17.0.0"):
        raise ValueError("unexpected Go or Unicode version")
    # The function above the table is written by hand; only the table is generated.
    text, table = stored.read_text(), "const PRINT_RANGES: &[(u32, u32)] = &[\n"
    head = text[:text.index(table) + len(table)]
    return {stored: (head + "".join(f"    (0x{low:x}, 0x{high:x}),\n" for low, high in data["print_ranges"])
                     + "];\n").encode()}


def nesting(found, work):
    import netdata_nesting

    made = netdata_nesting.capture(found["prometheus"]["oracle"], found["go"]["modcache"], output=work)
    return {testdata("netdata-nesting-capture.json.gz"): made}


# -- rules looser than bytes: (stored bytes, made bytes) -> (equal, report lines) ------------------------------------

def same_statistics_bindings(stored, made):
    """Equal when the ledgers bind the same cases, as the statistics capture's own check decides."""
    import gzip

    from histogram_statistics_reference import same_bindings

    old, new = (json.loads(gzip.decompress(data)) for data in (stored, made))
    if same_bindings(new, old):
        return True, ["  same bindings; only the case order differs: --write would only reorder the file"]
    return False, ["  the bindings differ (compared as the capture does, in any case order)"]


def same_deciding_answers(stored, made):
    """Equal when every answer that decides the replay is equal; the unmodified oracle's answers are counted."""
    import netdata_nesting

    report = netdata_nesting.compare_captures(stored, made)
    lines = [f"  deciding answers (exact flag, insertion-order answer): {len(report['deciding'])} of {report['cases']} "
             f"differ{': ' + ', '.join(report['deciding'][:10]) if report['deciding'] else ''}",
             f"  unmodified-oracle answers: {len(report['raw'])} of {report['cases']} differ; they follow Go map "
             "order and vary between two captures of the same programs"]
    lines += [f"  {key} (provenance, not checked): {old} -> {new}" for key, (old, new) in report["fields"].items()]
    return report["equal"], lines


@dataclass(frozen=True)
class Refresh:
    name: str
    make: Callable      # (inputs, work directory) -> {stored file: bytes}
    files: tuple        # the stored files: a path below src/crates, or TESTDATA + a name in the test data directory
    rule: str = "bytes"  # what "equal" means; shown by --list
    compare: Callable = None  # the rule when it is looser than bytes: (stored, made) -> (equal, lines)
    reads_stored: bool = False  # make() reads the stored file, so it needs one

    @property
    def testdata(self):
        return any(name.startswith(TESTDATA) for name in self.files)


def data_file(name):
    """A stored reference of the harness, named as Refresh.files names it: its path below src/crates."""
    return (layout.DATA / name).relative_to(layout.WORKSPACE).as_posix()


def ledger_refresh(name, module, file, histogram_first=False, **rule):
    return Refresh(name, ledger(module, file, histogram_first), (TESTDATA + file,), **rule)


REFRESHES = [
    ledger_refresh("histogram-ledger", "histogram_capture", "histogram-original-inputs.json"),
    ledger_refresh("trim-ledger", "trim_capture", "trim-original-inputs.json.gz"),
    ledger_refresh("histogram-functions-ledger", "histogram_functions_capture",
                   "histogram-functions-original-inputs.json.gz"),
    ledger_refresh("histogram-statistics-ledger", "histogram_statistics_capture",
                   "histogram-statistics-original-inputs.json.gz",
                   rule="same bindings in any case order; Go map order sets the order",
                   compare=same_statistics_bindings),
    ledger_refresh("numerical-ledger", "numerical_capture", "numerical-original-inputs.json.gz",
                   histogram_first=True),
    ledger_refresh("classic-ledger", "classic_capture", "classic-original-inputs.json.gz"),
    Refresh("histogram-bounds", generated(histogram_bounds_tables), ("promql-engine/src/histogram/bounds_table.rs",)),
    Refresh("regex-tables", generated(regex_tables),
            ("go-compat/go-regex/src/unicode.rs",
             "go-compat/go-regex/src/selector/normalization_data.rs")),
    Refresh("api-limits", api_limits, (data_file("api-limit-original.json"),)),
    Refresh("parser-cases", parser_cases, (TESTDATA + "parser-cases.json.gz",)),
    Refresh("literal-cases", literal_cases, (data_file("literal-cases.json"),), reads_stored=True),
    Refresh("unicode-print-ranges", unicode_print_ranges, ("go-compat/go-regex/src/printable.rs",), reads_stored=True),
    Refresh("nesting", nesting, (TESTDATA + "netdata-nesting-capture.json.gz",),
            rule="same deciding answers: the exact flag and insertion-order answer of every case",
            compare=same_deciding_answers),
]
BY_NAME = {refresh.name: refresh for refresh in REFRESHES}


def stored_paths(refresh):
    return [testdata(name[len(TESTDATA):]) if name.startswith(TESTDATA) else layout.WORKSPACE / name
            for name in refresh.files]


def inside(path, folder):
    return Path(path).resolve().is_relative_to(Path(folder).resolve())


def forbidden(data):
    """Where no output directory may be: the harness sources, the crates' sources and the test data directory."""
    return (layout.ROOT, *layout.SOURCES, Path(data))


def output_targets(directory, names, stored, forbidden):
    """The files DIRECTORY would receive, one per name; raise ValueError when that could touch a stored file.

    stored: every stored file of every mode. forbidden: directories no output may go to (the sources, the test
    data). A target that exists already is refused too: nothing is overwritten.
    """
    directory = Path(directory)
    for root in forbidden:
        if inside(directory, root):
            raise ValueError(f"{directory} is inside {root}; choose a directory for the results outside it")
    stored = {Path(path).resolve() for path in stored}
    targets = [directory / name for name in names]
    for target in targets:
        if target.resolve() in stored:
            raise ValueError(f"{target} is a stored file; --write replaces stored files")
        if target.exists() or target.is_symlink():
            raise ValueError(f"{target} exists; choose an empty directory")
    return targets


def _temporary(path, content):
    """Write `content` to a new temporary file next to `path`, synced, with the mode `path` has; return it."""
    descriptor, name = tempfile.mkstemp(prefix=f".{path.name}.", suffix=".refresh", dir=path.parent)
    try:
        with os.fdopen(descriptor, "wb") as stream:
            stream.write(content)
            stream.flush()
            os.fsync(stream.fileno())
        mode = stat.S_IMODE(path.stat().st_mode) if path.exists() else 0o644
        os.chmod(name, mode)
    except BaseException:
        os.unlink(name)
        raise
    return Path(name)


def replace_files(files, temporary=_temporary):
    """Replace every file of `files` ({path: bytes}) or none.

    Every new content goes to a synced temporary file in its target's directory first; only when all exist does
    os.replace swap them in, one after the other. A failure before that removes the temporary files and leaves every
    stored file as it was.
    """
    made = {}
    try:
        for path, content in files.items():
            made[path] = temporary(Path(path), content)
        for path, made_path in made.items():
            os.replace(made_path, path)
        for folder in {Path(path).parent for path in made}:
            descriptor = os.open(folder, os.O_RDONLY)
            try:
                os.fsync(descriptor)
            finally:
                os.close(descriptor)
    finally:
        for made_path in made.values():
            if made_path.exists():
                made_path.unlink()


def digest_pin(path, content):
    """What testdata.sha256 needs for this test data content: the line, or a note that it pins no such file."""
    pinned = DIGESTS.read_text().split() if DIGESTS.exists() else []
    if path.name not in pinned:
        return f"{DIGESTS} pins no {path.name}"
    return (f"{DIGESTS} (and the netdata/testdata repository) needs this line:\n"
            f"    {hashlib.sha256(content).hexdigest()}  {path.name}")


def compared(refresh, stored, content):
    """(verdict, equal, report lines) of one made file against its stored file."""
    if not stored.exists():
        return "no stored file to compare with", False, []
    old = stored.read_bytes()
    sizes = f"{len(content)} bytes, sha256 {hashlib.sha256(content).hexdigest()}"
    if old == content:
        return "equal", True, [f"  {sizes}"]
    sizes += f"; stored: {len(old)} bytes, sha256 {hashlib.sha256(old).hexdigest()}"
    if refresh.compare is None:
        return "different", False, [f"  {sizes}"]
    equal, lines = refresh.compare(old, content)
    verdict = f"equal by its rule ({refresh.rule}), not byte for byte" if equal else "different"
    return verdict, equal, [f"  {sizes}", *lines]


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("name", nargs="?", choices=sorted(BY_NAME), metavar="NAME")
    parser.add_argument("directory", nargs="?", type=Path, help="write the result here and compare it")
    parser.add_argument("--list", action="store_true", help="list the names, their files and their rules")
    parser.add_argument("--write", action="store_true", help="replace the stored file with the result")
    parser.add_argument("--testdata", action="store_true", help="allow --write into the test data directory")
    args = parser.parse_args()
    if args.list:
        for refresh in REFRESHES:
            print(f"{refresh.name:28} {', '.join(refresh.files)}\n{'':28} equal: {refresh.rule}")
        return 0
    if args.name is None or (args.directory is None) == (not args.write):
        parser.error("give NAME and either DIRECTORY or --write")
    if "PYTEST_CURRENT_TEST" in os.environ:
        parser.error("refresh.py does not run from a test")
    layout.importable()
    found = inputs("go", "testdata", "prometheus")
    data = Path(found["testdata"]["directory"])
    refresh = BY_NAME[args.name]
    paths = stored_paths(refresh)
    if args.write and refresh.testdata and not args.testdata:
        parser.error(f"{args.name} replaces a file in the test data directory {data}; add --testdata as well")
    targets = None
    if args.directory is not None:
        every = [path for other in REFRESHES for path in stored_paths(other)]
        try:
            targets = output_targets(args.directory, [path.name for path in paths], every, forbidden(data))
        except ValueError as error:
            parser.error(str(error))
    missing = [path for path in paths if not path.exists()]
    if missing and refresh.reads_stored:
        for path in missing:
            print(f"{path}: no stored file to compare with; {args.name} makes its inputs from it")
        return 1
    from build import scratch_root

    with tempfile.TemporaryDirectory(prefix=f"refresh-{args.name}-", dir=scratch_root()) as work:
        made = refresh.make(found, Path(work))
    if set(made) != set(paths):
        raise SystemExit(f"{args.name} made {sorted(map(str, made))}, not its stored files {sorted(map(str, paths))}")
    results = {path: compared(refresh, path, made[path]) for path in paths}
    if args.write:
        changed = {path: made[path] for path in paths if made[path] != (path.read_bytes() if path.exists() else None)}
        replace_files(changed)
        for path, (verdict, _, lines) in results.items():
            print(f"{path}: {'written' if path in changed else 'unchanged'} (the result was {verdict})")
            for line in lines:
                print(line)
            if path in changed and inside(path, data):
                print("  " + digest_pin(path, made[path]))
        return 0
    for target in targets:
        target.parent.mkdir(parents=True, exist_ok=True)
    for path, target in zip(paths, targets, strict=True):
        with target.open("xb") as stream:
            stream.write(made[path])
        verdict, _, lines = results[path]
        print(f"{target}: {verdict} (stored: {path})")
        for line in lines:
            print(line)
        if inside(path, data) and verdict != "equal":
            print("  --write would replace the stored file; then " + digest_pin(path, made[path]))
    return 0 if all(equal for _, equal, _ in results.values()) else 1


if __name__ == "__main__":
    raise SystemExit(main())
