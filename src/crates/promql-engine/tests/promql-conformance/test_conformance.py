# SPDX-License-Identifier: GPL-3.0-or-later
"""Every conformance test group, and the query case lists.

A test group has a capture (run Prometheus, store what it answers) and a check (give the same inputs to the Rust
engine through a helper program, compare the answers).

A `Group` runs both in this process: its `capture` and `check` are functions of a `Run`, which hands them their
inputs, a directory for their output and the captures they may read; `check` returns a `verdict.Verdict`.

Every group and every case list states how many cases it compares: a generator that produces fewer cases fails its
test instead of passing with less.

The query case lists of `case_lists.py` are captured and replayed in this process, and tested one list and page size
at a time; a list passes when its failing cases are exactly those recorded in `known_differences.json`, whose
"classes" object describes each kind of difference.

Every group must pass: a known difference of a query case list is recorded per case, not as a failing group.
"""
from dataclasses import dataclass, field
from importlib import import_module
import json
import re
from typing import Callable
import warnings

import pytest

import case_lists
from conftest import INPUTS, Broken, Missing, rerun_options, together
from verdict import Verdict

HELPERS = ("helpers",)
GO = ("helpers", "go")
PROMETHEUS = ("helpers", "go", "prometheus")
TESTDATA = ("helpers", "testdata")
REFERENCES = PROMETHEUS + ("testdata",)


@dataclass(frozen=True)
class Group:
    """A test group whose capture and check run in this process."""
    name: str
    check: Callable             # (Run) -> Verdict
    capture: Callable = None    # (Run) -> Path of the capture; run once per session and process
    uses: tuple = ()            # other groups whose captures check or capture reads (Run.captured)
    paged: bool = False         # one test per page size; Run.page is set
    strict_bits: bool = False   # Verdict.bits fail the test too
    needs: tuple = PROMETHEUS
    # The cases check compares, at every page size; a changed count fails. None only where the count varies.
    cases: int = field(kw_only=True)
    unit: str = field(default="cases", kw_only=True)  # what `cases` counts, where it is not query cases


def module(name):
    """Import a check module when its group runs: a module that fails to import fails only its own groups."""
    return import_module(name)


def kernel(name, producer, helper="kernel", source=lambda run: run.modcache, **rest):
    """A kernel group: a Go capture of `source(run)` (the module cache by default), compared through `helper`."""
    return Group(name, check=lambda run: module(name).check(run.captured(), run.helper(helper), output=run.output),
                 capture=lambda run: module(producer).capture(source(run), output=run.output),
                 **{"needs": REFERENCES} | rest)


GROUPS = [
    # Prometheus's own test files: 2,243 eval commands, 21,442 requests.
    Group("upstream_inventory", cases=21, unit="test files",
          check=lambda run: module("upstream_inventory").check(run.upstream), needs=("go", "prometheus")),
    # The selector lists' input ledgers equal the tables of Prometheus's own tests (prefix, suffix).
    Group("selector_extraction", cases=2, unit="input ledgers",
          check=lambda run: module("selector_source_cases").check_sources(run.upstream), needs=("go", "prometheus")),
    Group("upstream_evaluation", cases=21442,
          check=lambda run: module("query").check(run.captured(), run.upstream, run.oracle, run.helper("query"),
                                                  page_size=run.page, output=run.output),
          capture=lambda run: module("upstream_capture").capture(run.upstream, run.modcache, output=run.output),
          paged=True),
    Group("upstream_lexer", cases=164,
          check=lambda run: module("frontend").check(run.captured("upstream_evaluation"), run.helper("frontend")),
          uses=("upstream_evaluation",)),
    Group("upstream_parser", cases=356,
          check=lambda run: module("parser").check(run.captured("upstream_evaluation"), run.helper("frontend"),
                                                   output=run.output),
          uses=("upstream_evaluation",)),

    # Frontend tables.
    Group("literals", cases=32, check=lambda run: module("literals").check(run.helper("frontend")), needs=HELPERS),
    Group("parser_cases", cases=784,
          check=lambda run: module("parser_cases").check(run.helper("frontend"), output=run.output), needs=TESTDATA),
    Group("float_literals", cases=13087,
          check=lambda run: module("float_literals").check(run.captured(), run.helper("frontend"), output=run.output),
          capture=lambda run: module("float_literals").capture(output=run.output)),
    Group("float_text", cases=80942,
          check=lambda run: module("float_text").check(run.captured(), run.helper("frontend"), output=run.output),
          capture=lambda run: module("float_text").capture(run.modcache, output=run.output)),
    kernel("regex_cases", "regex_capture", helper="frontend", cases=21320),
    Group("histogram_annotations", cases=1583,
          check=lambda run: module("histogram_annotations").check(run.captured(), run.helper("frontend"),
                                                                  output=run.output),
          capture=lambda run: module("histogram_annotations").capture(run.modcache, output=run.output)),

    # Value kernels, compared one function at a time.
    kernel("histogram", "histogram_capture", cases=6410),
    kernel("trim", "trim_capture", cases=1661),
    kernel("histogram_functions", "histogram_functions_capture", cases=7611),
    kernel("histogram_statistics", "histogram_statistics_capture", cases=1270),
    kernel("numerical", "numerical_capture", source=lambda run: run.captured("histogram"), uses=("histogram",),
           cases=26446),
    Group("numerical_bits", cases=26446,
          check=lambda run: module("numerical").check(run.captured("numerical"), run.helper("kernel"),
                                                      output=run.output),
          uses=("numerical",), strict_bits=True, needs=REFERENCES),
    kernel("classic", "classic_capture", cases=2602),
    Group("classic_mutation", cases=690,
          check=lambda run: module("classic_mutation").check(run.captured("classic"), run.helper("kernel"),
                                                             output=run.output),
          uses=("classic",), strict_bits=True, needs=REFERENCES),
    Group("classic_replay", cases=16676,
          check=lambda run: module("classic_replay").check(run.captured("classic"), run.captured(),
                                                           run.helper("kernel"), output=run.output),
          capture=lambda run: module("classic_replay").capture(run.modcache, output=run.output),
          uses=("classic",), strict_bits=True, needs=REFERENCES),
    Group("go_sort", cases=9539,
          check=lambda run: module("go_sort").check(run.captured(), run.helper("kernel"), output=run.output),
          capture=lambda run: module("go_sort").capture(output=run.output), needs=GO),
    Group("selection_order", cases=13828,
          check=lambda run: module("selection_order").check(run.captured(), run.helper("kernel"), output=run.output),
          capture=lambda run: module("selection_order").capture(run.upstream, output=run.output)),
    # Its capture is also the input of the case row `limit`.
    Group("ratio_sampler", cases=450,
          check=lambda run: module("ratio_sampler").check(run.captured(), run.helper("kernel"), output=run.output),
          capture=lambda run: module("ratio_sampler").capture(run.upstream, output=run.output), needs=REFERENCES),
    Group("portable_arithmetic", cases=19214,
          check=lambda run: module("portable_arithmetic").check(run.captured(), run.helper("kernel"),
                                                                run.helper("query"), run.helper("frontend"),
                                                                page_size=run.page, output=run.output),
          capture=lambda run: module("portable_arithmetic").capture(run.upstream, output=run.output),
          paged=True, strict_bits=True, needs=REFERENCES),

    # Requests and protocol text with stored references.
    Group("precision", cases=27, check=lambda run: module("precision").check(run.helper("query"), output=run.output),
          needs=HELPERS),
    Group("public_hour", cases=6,
          check=lambda run: module("public_hour").check(run.helper("query"), page_size=run.page,
                                                        output=run.output),
          paged=True, strict_bits=True, needs=HELPERS),
    Group("protocol_primitives", cases=230,
          check=lambda run: module("protocol_primitives").check(run.helper("protocol"), output=run.output),
          needs=TESTDATA),
    Group("protocol_api_limits", cases=34,
          check=lambda run: module("protocol_primitives").check(run.helper("protocol"), output=run.output,
                                                                reference=module("protocol_primitives").API_LIMITS),
          needs=HELPERS),
    Group("testdata_digests", cases=16, check=lambda run: module("reference_json").verify_digests(), needs=TESTDATA),
    Group("netdata_composition", cases=2880,
          check=lambda run: module("netdata_composition").check(run.helper("query"), page_size=run.page),
          paged=True, strict_bits=True, needs=TESTDATA),
    Group("netdata_nesting", cases=9020,
          check=lambda run: module("netdata_nesting").check(run.helper("query"), page_size=run.page),
          paged=True, strict_bits=True, needs=TESTDATA),

    # Queries with a script of their own; the other query case lists are the rows of test_case_list below.
    Group("preprocessing_flags", cases=150,
          check=lambda run: module("preprocessing_flags").check(run.captured(), run.helper("query"), output=run.output),
          capture=lambda run: module("preprocessing_flags").capture(run.upstream, output=run.output), needs=REFERENCES),

    # The generated Rust tables under src/ match what the generators produce (refresh.py rewrites them).
    Group("generated_regex_tables", cases=2, unit="files",
          check=lambda run: module("regex_unicode").check(run.modcache, output=run.output),
          needs=("go", "prometheus", "rustfmt")),
    Group("generated_histogram_bounds", cases=1, unit="files",
          check=lambda run: module("histogram_bounds").check(run.captured("histogram"), output=run.output),
          uses=("histogram",), needs=REFERENCES + ("rustfmt",)),
]

BY_NAME = {group.name: group for group in GROUPS}


def shared_variables(groups):
    """Pairs of groups whose functions read one variable: a loop variable bound late gives every row its last value.

    Bind such a value early, with a default argument or functools.partial.
    """
    owners, shared = {}, []
    for group in groups:
        for function in (group.check, group.capture):
            for cell in getattr(function, "__closure__", None) or ():
                owner = owners.setdefault(id(cell), group.name)
                if owner != group.name:
                    shared.append((owner, group.name))
    return shared


def check_table(groups):
    """Reject a table entry that could only fail for a reason of its own making."""
    by_name = {group.name: group for group in groups}
    assert len(by_name) == len(groups), "test group names must be unique"
    shared = shared_variables(groups)
    assert not shared, f"groups whose functions share a variable (bind it early): {shared}"
    for group in groups:
        assert set(group.needs) <= set(INPUTS), f"{group.name}: unknown input in {group.needs}"
        assert callable(group.check), f"{group.name}: check is not callable"
        assert group.capture is None or callable(group.capture), f"{group.name}: capture is not callable"
        assert group.cases is None or type(group.cases) is int and group.cases > 0, f"{group.name}: cases {group.cases}"
        for name in group.uses:
            other = by_name.get(name)
            assert other and other.capture and other is not group, f"{group.name}: no capture named {name}"
            assert set(other.needs) <= set(group.needs), f"{group.name}: lacks the inputs of {other.name}"
        families = {family(by_name[name], by_name) for name in group.uses}
        assert len(families) <= 1, f"{group.name}: uses captures of several families {sorted(families)}"


def family(group, by_name=None):
    """The capture a group's tests hang on; a parallel run keeps a family in one worker."""
    by_name = BY_NAME if by_name is None else by_name
    return family(by_name[group.uses[0]], by_name) if group.uses else group.name


check_table(GROUPS)
case_lists.known_differences()
case_lists.statistics_differences()


def parameters(paged):
    return [pytest.param(group, id=group.name, marks=[together(family(group))])
            for group in GROUPS if group.paged == paged]


class Run:
    """What a Group's capture and check get: the inputs the group declares, a directory and the captures it uses."""

    def __init__(self, toolbox, group, tmp_path, directory, page=None):
        self._toolbox, self._group, self._tmp_path = toolbox, group, tmp_path
        self._directory, self._page, self._output = directory, page, None

    def _input(self, name):
        if name not in self._group.needs:
            raise LookupError(f"{self._group.name} does not declare the input {name}")
        found = self._toolbox.find(name)
        if isinstance(found, (Missing, Broken)):
            raise LookupError(f"{name}: {found.reason}")
        return found

    def helper(self, name):
        """The helper program query, kernel, frontend or protocol."""
        return self._input("helpers")[name]

    @property
    def modcache(self):
        """The Go module cache holding the pinned sources."""
        return self._input("go")["modcache"]

    @property
    def upstream(self):
        """The pinned Prometheus sources."""
        return self._input("prometheus")["source"]

    @property
    def oracle(self):
        """The oracle program built from the pinned Prometheus sources."""
        return self._input("prometheus")["oracle"]

    @property
    def page(self):
        """The page size of this test; only a paged group has one."""
        if self._page is None:
            raise LookupError(f"{self._group.name} is not paged")
        return self._page

    @property
    def output(self):
        """A new directory for this capture or check in the run's scratch, removed at the end unless --promql-keep.

        Every Run gets its own, so a capture that runs again after a failure never meets the first one's files.
        """
        if self._output is None:
            self._output = self._toolbox.scratch(self._directory)
        return self._output

    def captured(self, name=None):
        """The directory of this group's own capture, or of the capture of a group named in its `uses`."""
        if name is None:
            if self._group.capture is None:
                raise LookupError(f"{self._group.name} has no capture of its own")
            return captured(self._toolbox, self._group, self._tmp_path)
        if name not in self._group.uses:
            raise LookupError(f"{self._group.name} does not declare that it uses the capture of {name}")
        return captured(self._toolbox, BY_NAME[name], self._tmp_path)


def captured(toolbox, group, tmp_path):
    """The directory of a group's capture, made once per session."""
    return toolbox.capture(group.name, lambda: group.capture(Run(toolbox, group, tmp_path, f"capture-{group.name}")))


def rerun_hint(group, page_size, options=()):
    """The command that runs this test again and keeps its evidence; `options` are the run's rerun_options."""
    if page_size is None:
        test, pages = f"test_group[{group.name}]", ""
    else:
        test, pages = f"test_group_by_page_size[page{page_size}-{group.name}]", f" --promql-pages {page_size}"
    return (f"Run it again keeping the evidence: python3 -m pytest tests/promql-conformance/test_conformance.py "
            f"-k '{test}'{pages}{''.join(' ' + word for word in options)} --promql-keep")


def failure(group, verdict, failing, page_size, keep, options=()):
    """The message of a failed check: what failed, the counts, the evidence if the run keeps it, how to run it again."""
    where = group.name if page_size is None else f"{group.name} at page size {page_size}"
    shown = ", ".join(failing[:20]) + (f", and {len(failing) - 20} more" if len(failing) > 20 else "")
    lines = [f"{where}: {len(failing)} of {verdict.cases} cases fail: {shown}"]
    if verdict.summary:
        lines.append("summary: " + json.dumps(verdict.summary, default=str)[:4000])
    if verdict.evidence is not None and keep:
        lines.append(f"evidence: {verdict.evidence}")
    lines.append(rerun_hint(group, page_size, options))
    return "\n".join(lines)


def run_group(toolbox, group, tmp_path, properties, page_size=None):
    """Run one test of a group; its counts go to `properties` (the test's JUnit properties)."""
    toolbox.need(*group.needs)
    options = rerun_options(toolbox.config)
    directory = f"group-{group.name}" + ("" if page_size is None else f"-page{page_size}")
    run = Run(toolbox, group, tmp_path, directory, page_size)
    try:
        verdict, problem = toolbox.call(lambda: group.check(run)), None
    except pytest.fail.Exception as error:
        verdict, problem = None, error.msg
    if problem is None and not isinstance(verdict, Verdict):
        problem = f"{group.name}: the check returned {type(verdict).__name__}, not a Verdict"
    if problem is None and group.strict_bits and not verdict.bits_checked:
        problem = (f"{group.name} fails on bit differences, but its check did not compare bit patterns "
                   "(build its Verdict with Verdict.from_report)")
    if problem is not None:
        pytest.fail(f"{problem}\n{rerun_hint(group, page_size, options)}", pytrace=False)
    properties.extend((("cases", verdict.cases), ("failing", len(verdict.failing)),
                       ("bit_differences", len(verdict.bits))))
    if "statistics" in verdict.summary:
        statistics = verdict.summary["statistics"]
        properties.extend((("statistics_compared", statistics["compared"]),
                           *((EQUAL_PROPERTIES[figure], count) for figure, count in statistics["equal"].items())))
    if group.cases is not None and verdict.cases != group.cases:
        where = group.name if page_size is None else f"{group.name} at page size {page_size}"
        pytest.fail(f"{where}: expected {group.cases} {group.unit}, compared {verdict.cases}\n"
                    f"{rerun_hint(group, page_size, options)}", pytrace=False)
    # An id with a semantic failure and a bit difference is one failing case.
    failing = tuple(dict.fromkeys(verdict.failing + (verdict.bits if group.strict_bits else ())))
    if failing:
        message = failure(group, verdict, failing, page_size, toolbox.config.getoption("--promql-keep"), options)
        pytest.fail(toolbox.redact(message), pytrace=False)


@pytest.mark.parametrize("group", parameters(paged=True))
def test_group_by_page_size(toolbox, group, page_size, tmp_path, request):
    run_group(toolbox, group, tmp_path, request.node.user_properties, page_size)


@pytest.mark.parametrize("group", parameters(paged=False))
def test_group(toolbox, group, tmp_path, request):
    run_group(toolbox, group, tmp_path, request.node.user_properties)


REPLAYS = {}  # row name -> {page size: summary}, or the replay's failure as text
# The JUnit property of each sample statistic: how many compared cases have it equal to Prometheus's.
EQUAL_PROPERTIES = {"total_queryable_samples": "total_equal", "samples_read": "read_equal",
                    "peak_samples": "peak_equal"}


def pages_of(row, pages):
    """The page sizes among `pages` at which the list runs."""
    return [page for page in pages if page in (row.page_sizes or pages)]


def case_list_parameters(pages):
    return [pytest.param(page, row, id=f"page{page}-{row.name}",
                         marks=[together(family(BY_NAME[row.inputs[0]]) if row.inputs else row.name)])
            for page in pages for row in case_lists.ROWS if page in pages_of(row, pages)]


def pytest_generate_tests(metafunc):
    if metafunc.function is test_case_list:
        metafunc.parametrize(("page_size", "row"), case_list_parameters(metafunc.config.promql_pages))


def replayed(toolbox, row, tmp_path):
    """Replay a list at each of its page sizes, once: its reference is loaded and checked once."""
    if row.name not in REPLAYS:
        prometheus, query = toolbox.find("prometheus"), toolbox.find("helpers")["query"]
        inputs = {name: captured(toolbox, BY_NAME[name], tmp_path) for name in row.inputs}
        # The evidence of this run lives in its scratch directory, removed at the end unless --promql-keep.
        scratch = re.sub(r"[^\w.-]", "_", row.name)
        reference = toolbox.capture(f"case list {row.name}", lambda: case_lists.capture(
            row, prometheus["source"], prometheus["oracle"], inputs, toolbox.scratch(f"list-{scratch}"))["capture"])
        try:
            summaries = toolbox.call(lambda: case_lists.replay(
                row, reference, query, prometheus["oracle"], pages_of(row, toolbox.config.promql_pages),
                toolbox.scratch(f"list-{scratch}-replay"), toolbox.config.getoption("--promql-keep"),
                rerun_options(toolbox.config)))
        except pytest.fail.Exception as failure:
            REPLAYS[row.name] = failure.msg
        else:
            REPLAYS[row.name] = {summary["page_size"]: summary for summary in summaries}
    if isinstance(REPLAYS[row.name], str):
        pytest.fail(REPLAYS[row.name], pytrace=False)
    return REPLAYS[row.name]


def test_case_list(toolbox, row, page_size, tmp_path, request):
    toolbox.need(*REFERENCES)
    try:
        summary, problem = replayed(toolbox, row, tmp_path)[page_size], None
    except pytest.fail.Exception as error:
        summary, problem = None, error.msg
    options = rerun_options(toolbox.config)
    if problem is not None:
        pytest.fail(f"{problem}\n{case_lists.rerun_hint(row.name, page_size, options)}", pytrace=False)
    statistics = summary["statistics"]
    request.node.user_properties.extend((("cases", summary["cases"]), ("failing", summary["failing"]),
                                         ("bit_differences", summary["bit_differences"]),
                                         ("statistics_compared", statistics["compared"]),
                                         *((EQUAL_PROPERTIES[figure], count)
                                           for figure, count in statistics["equal"].items())))
    if row.cases is not None and summary["cases"] != row.cases:
        pytest.fail(f"{row.name} at page size {page_size}: expected {row.cases} cases, compared {summary['cases']}\n"
                    f"{case_lists.rerun_hint(row.name, page_size, options)}", pytrace=False)
    if summary["varying"]:
        warnings.warn(f"{row.name} at page size {page_size}: the verdict of these cases changes with Prometheus's "
                      f"answer from one run to the next; record them under R in known_differences.json: "
                      f"{summary['varying']}", stacklevel=1)
    if "message" in summary:
        pytest.fail(summary["message"], pytrace=False)
