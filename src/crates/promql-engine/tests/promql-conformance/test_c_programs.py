# SPDX-License-Identifier: GPL-3.0-or-later
"""The C programs of the harness, built against the engine's static library and run.

Every program except c_embedding.c and abi3-rejection.c is compiled once per session with the C compiler (`cc`),
as C11 with warnings as errors, and must exit 0 and end with its summary line. A program listed with `broken`
is expected to fail, for the reason given and with the `symptom` given: a regular expression that must match what
the compiler or the program printed. When it starts passing, the run fails until the marker is removed.

c_embedding.c and abi3-rejection.c are checked through c_embedding.py: the library's exports, the Rust and C
layouts, one test per installed compiler and the sanitizer build.

c_embedding.c and output_label_capacity.c also have modes: one narrower check each, selected by one argument. Each
mode is a test against the cc build. It must exit 0, and every line it prints must be a JSON object with a "pass"
value; their number is pinned in `MODES`, so a mode that checks less fails.
"""
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
import json
import os
import re
import subprocess

import pytest

import c_embedding
from conftest import KnownFailure, together

# One worker of a parallel run builds the library and compiles the programs, once.
pytestmark = together("C programs")
from build import scratch_root
import layout

EMBEDDING = ("c_embedding", "abi3-rejection")
# The rows of the table program, one test each. The program's --list must name the same rows.
ROWS = re.findall(r'^    \{"(\w+)", (?:RATE_MEMBERS|JOIN|GROUP_VALUES),',
                  (layout.C_SOURCES / "embedding_rows.c").read_text(), re.MULTILINE)


def assertion(text):
    """The failing assert, as the C library prints it."""
    return re.escape(text)


@dataclass(frozen=True)
class Program:
    name: str
    arguments: tuple = ()
    summary: str = ""    # key of the summary line, {"<summary>":"pass",...}; empty for a measurement
    broken: str = ""     # why the program is expected to fail
    symptom: str = ""    # what it prints when it fails for that reason


PROGRAMS = [
    Program("histogram_contributors", summary="histogram_contributors"),
    Program("native_group_maps", summary="native_group_maps"),
    Program("histogram_discovery", summary="histogram_discovery",
            broken="its provider-failure arm arms the fault on a cursor the engine no longer opens, so the query "
                   "succeeds instead of failing",
            symptom=assertion("status == expected[arm]")),
    Program("literal_rate", summary="literal_rate",
            broken="for changes() and resets() it replaces the values only in cursor_next; the engine also reads a "
                   "point through cursor_window_next, which serves the fixture's own value, so resets(m_total[4s]) + 2 "
                   "gives 4 where the table (and Prometheus on the replaced values) gives 5",
            symptom=assertion("point.value_bits == netdata_promql_double_bits(expressions[expression].expected)")),
    Program("native_endpoints", summary="native_endpoints",
            broken="it serves its histograms only through cursor_next; the engine also reads a point through "
                   "cursor_window_next, which serves the fixture's float, so it counts 37 where Prometheus counts 48 "
                   "for four histograms (the query helper gives 48 with the same histograms)",
            symptom=assertion("observed.statistics.samples.total_queryable_samples == 4 * ((176 + 8 + 8 * "
                              "source.width) / 16)")),
    Program("rank_completion", summary="rank_completion_embedding",
            broken="it expects the same workspace peak for 2048 and 4096 rows; the engine now keeps each ambiguous "
                   "rank as one float in the window, so the peak grows with the rows (c_embedding.c asserts that)",
            symptom=assertion("first == second && first_samples == second_samples")),
    Program("single_reset", summary="single_reset"),
    # Measurements: one run with small arguments checks their assertions. Nothing judges the numbers they print.
    Program("label_comparison", ("8", "16", "0", "0", "1", "17")),
    Program("matrix_page_reuse", ("1025", "17", "1", "0", "1", "0")),
    Program("control_poll", ("1", "100000")),
    Program("output_label_capacity", ("4", "16", "query")),
    Program("adapter_page_cost", ("1025", "17", "sum_over_time", "1", "2"),
            broken="it expects a borrowed page view of one page; the engine hands points over by value and has no "
                   "borrowed view (peak 0)",
            symptom=assertion("observed.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].peak == maximum * "
                              "sizeof(netdata_promql_sample_t)")),
    Program("rank_prefix", summary="rank_prefix_embedding",
            broken="it replaces the values only in cursor_next and expects the median 1; the engine returns 1024.5, "
                   "the median of the fixture's own values, so it does not read them through that callback alone",
            symptom=assertion("point.value_bits == UINT64_C(0x3ff0000000000000)")),
]


# Every mode, with the number of pass lines it prints.
MODES = [
    ("c_embedding", "--absence-only", 1),
    ("c_embedding", "--aggregate-joins-only", 417),
    ("c_embedding", "--count-values-borrowed-delayed-only", 12),
    ("c_embedding", "--count-values-borrowed-only", 12),
    ("c_embedding", "--count-values-delayed-only", 12),
    ("c_embedding", "--count-values-only", 12),
    ("c_embedding", "--count-windows-only", 1),
    ("c_embedding", "--derived-kind-delayed-only", 3),
    ("c_embedding", "--derived-kind-only", 3),
    ("c_embedding", "--empty-groups-only", 105),
    ("c_embedding", "--grouped-only", 2),
    ("c_embedding", "--instant-sets-delayed-only", 55),
    ("c_embedding", "--instant-sets-only", 55),
    ("c_embedding", "--mapped-rate-only", 41),
    ("c_embedding", "--owned-labels-only", 216),
    ("c_embedding", "--range-rates-only", 261),
    ("c_embedding", "--regex-only", 3),
    ("c_embedding", "--scheduled-labels-only", 96),
    ("c_embedding", "--single-group-values-delayed-only", 38),
    ("c_embedding", "--single-group-values-only", 38),
    ("c_embedding", "--sort-only", 3),
    ("c_embedding", "--window-folds-only", 885),
    ("c_embedding", "--wrapped-aggregate-joins-only", 521),
    ("output_label_capacity", "--metadata-controls", 1),
]


def marks(program):
    return [pytest.mark.xfail(strict=True, raises=KnownFailure, reason=program.broken)] if program.broken else []


class Programs:
    """Compiles the programs once per session, all at the first request, into this run's scratch directory."""

    def __init__(self, toolbox):
        self.toolbox = toolbox
        self.built = None

    def __call__(self, name):
        """The built program, or the compiler's complaint."""
        if self.built is None:
            library = self.toolbox.find("library")
            cc = self.toolbox.find("cc")["command"]
            output = self.toolbox.scratch("c-programs")

            def build(name):
                binary = output / name
                command = [*cc, "-std=c11", "-O2", "-Wall", "-Wextra", "-Werror", "-I", str(layout.CRATE / "include"),
                           str(layout.C_SOURCES / f"{name}.c"), str(library.archive), *library.link, "-o", str(binary)]
                try:
                    done = subprocess.run(command, capture_output=True, text=True, timeout=600)
                except OSError as failure:
                    return f"compiling {name}.c failed:\n$ {' '.join(command)}\n{failure}"
                if done.returncode:
                    return f"compiling {name}.c failed:\n$ {' '.join(command)}\n{done.stdout}{done.stderr}"
                return binary

            names = ["c_embedding", "embedding_rows", *(program.name for program in PROGRAMS)]
            with ThreadPoolExecutor(os.cpu_count() or 1) as pool:
                self.built = dict(zip(names, pool.map(build, names)))
        return self.built[name]


@pytest.fixture(scope="session")
def programs(toolbox):
    return Programs(toolbox)


def run(programs, name, arguments, tmp_path, summary, symptom=""):
    """Build and run one program; fail unless it exits 0 and ends with its summary line."""
    binary = programs(name)
    if isinstance(binary, str):
        failure, output = binary, binary
    else:
        scratch = tmp_path / "scratch"
        scratch.mkdir()
        # The fixture's temporary-storage callback needs an absolute directory.
        env = dict(os.environ, NETDATA_PROMQL_FIXTURE_SCRATCH=str(scratch))
        done = subprocess.run([str(binary), *arguments], cwd=tmp_path, env=env, capture_output=True, text=True,
                              timeout=600)
        output = done.stdout + done.stderr
        lines = done.stdout.strip().splitlines()
        try:
            last = json.loads(lines[-1]) if lines else None
        except ValueError:
            last = None
        tail = "\n".join(output.strip().splitlines()[-10:])
        if done.returncode:
            failure = f"{name} {' '.join(arguments)} exited {done.returncode}\n{tail}"
        elif not isinstance(last, dict) or (summary and last.get(summary) != "pass"):
            failure = f"{name} {' '.join(arguments)} did not end with its summary line\n{tail}"
        else:
            return last
    if symptom and re.search(symptom, output):
        raise KnownFailure(failure, pytrace=False)
    pytest.fail(failure, pytrace=False)


def checked_mode(binary, mode, lines, tmp_path):
    """Run one mode; fail unless it exits 0 and prints exactly `lines` lines, each a JSON object with a "pass" value.

    A failed check aborts the program (assert), which is a nonzero exit.
    """
    scratch = tmp_path / "scratch"
    scratch.mkdir()
    env = dict(os.environ, NETDATA_PROMQL_FIXTURE_SCRATCH=str(scratch))
    done = subprocess.run([str(binary), mode], cwd=tmp_path, env=env, capture_output=True, text=True, timeout=600)
    tail = "\n".join((done.stdout + done.stderr).strip().splitlines()[-10:])
    if done.returncode:
        pytest.fail(f"{binary.name} {mode} exited {done.returncode}\n{tail}", pytrace=False)
    printed = done.stdout.splitlines()
    for line in printed:
        try:
            value = json.loads(line)
        except ValueError:
            value = None
        if not isinstance(value, dict) or "pass" not in value.values():
            pytest.fail(f"{binary.name} {mode} printed a line that is not a pass line: {line[:200]}", pytrace=False)
    if len(printed) != lines:
        pytest.fail(f"{binary.name} {mode}: expected {lines} pass lines, printed {len(printed)}", pytrace=False)


def test_every_program_is_listed():
    """A C program nobody builds breaks without anyone noticing."""
    sources = {path.stem for path in layout.C_SOURCES.glob("*.c")}
    listed = {*EMBEDDING, "embedding_rows", *(program.name for program in PROGRAMS)}
    assert sources == listed
    assert len(ROWS) == len(set(ROWS)) > 0


def test_every_mode_is_listed():
    """A mode nobody runs breaks without anyone noticing."""
    found = {(path.stem, mode) for path in layout.C_SOURCES.glob("*.c")
             for mode in re.findall(r'strcmp\(argv\[1\], "(--[\w-]+)"\)', path.read_text())}
    listed = [(program, mode) for program, mode, _ in MODES]
    assert found - {("embedding_rows", "--list")} == set(listed)
    assert len(listed) == len(set(listed))


def test_row_roster(toolbox, programs):
    toolbox.need("library", "cc")
    binary = programs("embedding_rows")
    if isinstance(binary, str):
        pytest.fail(binary, pytrace=False)
    done = subprocess.run([str(binary), "--list"], capture_output=True, text=True, check=True, timeout=600)
    assert done.stdout.split() == ROWS


@pytest.mark.parametrize("row", ROWS)
def test_row(toolbox, programs, row, tmp_path):
    toolbox.need("library", "cc")
    summary = run(programs, "embedding_rows", (row,), tmp_path, row)
    assert summary.get("cases", 0) > 0


@pytest.mark.parametrize("program, mode, lines", MODES, ids=[mode.removeprefix("--") for _, mode, _ in MODES])
def test_mode(toolbox, programs, program, mode, lines, tmp_path):
    toolbox.need("library", "cc")
    binary = programs(program)
    if isinstance(binary, str):
        pytest.fail(binary, pytrace=False)
    checked_mode(binary, mode, lines, tmp_path)


@pytest.mark.parametrize("program", [pytest.param(program, id=program.name, marks=marks(program))
                                     for program in PROGRAMS])
def test_program(toolbox, programs, program, tmp_path):
    toolbox.need("library", "cc")
    run(programs, program.name, program.arguments, tmp_path, program.summary, program.symptom)


# -- c_embedding.c and abi3-rejection.c, through c_embedding.py ------------------------------------------------


class Embedding:
    """One c_embedding.Qualification of the session's library, made when a test first asks for it."""

    def __init__(self, toolbox):
        self.toolbox = toolbox
        self.check = None

    def __call__(self, *tools):
        """The qualification, once the library and the given tools are present."""
        self.toolbox.need("library")
        for tool in tools:
            self.toolbox.need_tool(tool, "library" if tool == "rustc" else "cc")
        if self.check is None:
            self.check = c_embedding.Qualification(self.toolbox.find("library"), self.toolbox.scratch("c-embedding"))
        return self.check


@pytest.fixture(scope="session")
def embedding(toolbox):
    return Embedding(toolbox)


def test_exports(embedding):
    embedding("nm").exports()


def test_layout(embedding):
    check = embedding("rustc")
    if check.library.rlib is None:
        embedding.toolbox.lack("library", f"no rlib beside {check.library.archive} for the Rust side of the layout")
    check.rust_layout()


@pytest.mark.parametrize("compiler, language, standard", c_embedding.COMPILERS,
                         ids=[compiler for compiler, _, _ in c_embedding.COMPILERS])
def test_callers(embedding, compiler, language, standard):
    check = embedding(compiler)
    if check.library.rlib is not None:
        embedding("rustc")
    check.callers(compiler, language, standard)


def test_sanitizers(embedding):
    embedding("clang").sanitized()


def test_panic_abort_does_not_compile(toolbox):
    """The engine contains panics at its C boundary, which needs panic=unwind; another setting must not build."""
    toolbox.need_tool("cargo", "library")
    c_embedding.check_abort_rejected(toolbox.scratch("panic-abort"), scratch_root(), layout.CRATE, dict(os.environ))
