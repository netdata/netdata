# SPDX-License-Identifier: GPL-3.0-or-later
"""Every conformance test group, and the query case lists.

A test group has a capture (run Prometheus, store what it answers) and a check (give the same inputs to the Rust
engine through a helper program, compare the answers).

A `Group` runs both in this process: its `capture` and `check` are functions of a `Run`, which hands them their
inputs, a directory for their output and the captures they may read; `check` returns a `verdict.Verdict`.

A `Script` runs a capture script and a replay script, until every group is a `Group`. Arguments name their inputs
in braces:

    {query} {kernel} {frontend} {protocol}   the helper programs
    {upstream} {oracle} {modcache}           the pinned Prometheus sources, the oracle built from them, the Go cache
    {capture}                                the directory this group's capture reported
    {capture:NAME}                           the directory another group's capture reported
    {page}                                   the page size of this replay
    {output}                                 a fresh directory for this test
    {here}                                   this directory

The query case lists of `case_lists.py` are captured and replayed in this process, and tested one list and page size
at a time; a list passes when its failing cases are exactly those recorded in `known_differences.json`, whose
"classes" object describes each kind of difference.

Every group must pass: a known difference of a query case list is recorded per case, not as a failing group.
"""
from dataclasses import dataclass
from importlib import import_module
import json
import re
from typing import Callable
import warnings

import pytest

from build import scratch_root
import case_lists
from conftest import INPUTS, Broken, Missing, together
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


@dataclass(frozen=True)
class Script:
    """A test group run through its scripts, until it becomes a Group."""
    name: str
    replay: tuple          # script, then its arguments
    capture: tuple = ()    # script, then its arguments; run once per session
    paged: bool = False    # replay once per page size, with {page}
    needs: tuple = PROMETHEUS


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
    Group("upstream_inventory", check=lambda run: module("upstream_inventory").check(run.upstream),
          needs=("go", "prometheus")),
    Group("upstream_evaluation",
          check=lambda run: module("query").check(run.captured(), run.upstream, run.oracle, run.helper("query"),
                                                  page_size=run.page, output=run.output),
          capture=lambda run: module("capture").capture(run.upstream, run.modcache, output=run.output), paged=True),
    Group("upstream_lexer",
          check=lambda run: module("frontend").check(run.captured("upstream_evaluation"), run.helper("frontend")),
          uses=("upstream_evaluation",)),
    Group("upstream_parser",
          check=lambda run: module("parser").check(run.captured("upstream_evaluation"), run.helper("frontend"),
                                                   output=run.output),
          uses=("upstream_evaluation",)),

    # Frontend tables.
    Group("literals", check=lambda run: module("literals").check(run.helper("frontend")), needs=HELPERS),
    Group("parser_cases", check=lambda run: module("parser_cases").check(run.helper("frontend"), output=run.output),
          needs=TESTDATA),
    Group("float_literals",
          check=lambda run: module("float_literals").check(run.captured(), run.helper("frontend"), output=run.output),
          capture=lambda run: module("float_literals").capture(output=run.output)),
    Group("float_text",
          check=lambda run: module("float_text").check(run.captured(), run.helper("frontend"), output=run.output),
          capture=lambda run: module("float_text").capture(run.modcache, output=run.output)),
    kernel("regex_cases", "regex_capture", helper="frontend"),
    Group("histogram_annotations",
          check=lambda run: module("histogram_annotations").check(run.captured(), run.helper("frontend"),
                                                                  output=run.output),
          capture=lambda run: module("histogram_annotations").capture(run.modcache, output=run.output)),

    # Value kernels, compared one function at a time.
    kernel("histogram", "histogram_capture"),
    kernel("trim", "trim_capture"),
    kernel("histogram_functions", "histogram_functions_capture"),
    kernel("histogram_statistics", "histogram_statistics_capture"),
    kernel("numerical", "numerical_capture", source=lambda run: run.captured("histogram"), uses=("histogram",)),
    Group("numerical_bits", check=lambda run: module("numerical").check(run.captured("numerical"), run.helper("kernel"),
                                                                         output=run.output),
          uses=("numerical",), strict_bits=True, needs=REFERENCES),
    kernel("classic", "classic_capture"),
    Group("classic_mutation",
          check=lambda run: module("classic_mutation").check(run.captured("classic"), run.helper("kernel"),
                                                             output=run.output),
          uses=("classic",), strict_bits=True, needs=REFERENCES),
    Group("classic_replay",
          check=lambda run: module("classic_replay").check(run.captured("classic"), run.captured(),
                                                           run.helper("kernel"), output=run.output),
          capture=lambda run: module("classic_replay").capture(run.modcache, output=run.output),
          uses=("classic",), strict_bits=True, needs=REFERENCES),
    Group("go_sort",
          check=lambda run: module("go_sort").check(run.captured(), run.helper("kernel"), output=run.output),
          capture=lambda run: module("go_sort").capture(output=run.output), needs=GO),
    Group("selection_order",
          check=lambda run: module("selection_order").check(run.captured(), run.helper("kernel"), output=run.output),
          capture=lambda run: module("selection_order").capture(run.upstream, output=run.output)),
    # Its capture is also the input of the case row `limit`.
    Group("ratio_sampler",
          check=lambda run: module("ratio_sampler").check(run.captured(), run.helper("kernel"), output=run.output),
          capture=lambda run: module("ratio_sampler").capture(run.upstream, output=run.output), needs=REFERENCES),
    Group("portable_arithmetic",
          check=lambda run: module("portable_arithmetic").check(run.captured(), run.helper("kernel"), run.helper("query"),
                                                                run.helper("frontend"), page_size=run.page,
                                                                output=run.output),
          capture=lambda run: module("portable_arithmetic").capture(run.upstream, output=run.output),
          paged=True, strict_bits=True, needs=REFERENCES),

    # Requests and protocol text with stored references.
    Group("precision", check=lambda run: module("precision").check(run.helper("query"), output=run.output),
          needs=HELPERS),
    Group("protocol_primitives",
          check=lambda run: module("protocol_primitives").check(run.helper("protocol"), output=run.output),
          needs=TESTDATA),
    Group("protocol_api_limits",
          check=lambda run: module("protocol_primitives").check(run.helper("protocol"), output=run.output,
                                                                reference=module("protocol_primitives").API_LIMITS),
          needs=HELPERS),
    # These three are the CI workflow's selection (.github/workflows/promql-conformance.yml).
    Group("testdata_digests", check=lambda run: module("reference_json").verify_digests(), needs=TESTDATA),
    Group("netdata_composition",
          check=lambda run: module("netdata_composition").check(run.helper("query"), page_size=run.page),
          paged=True, strict_bits=True, needs=TESTDATA),
    Group("netdata_nesting", check=lambda run: module("netdata_nesting").check(run.helper("query"), page_size=run.page),
          paged=True, strict_bits=True, needs=TESTDATA),

    # Queries with a script of their own; the other query case lists are the rows of test_case_list below.
    Group("preprocessing_flags",
          check=lambda run: module("preprocessing_flags").check(run.captured(), run.helper("query"), output=run.output),
          capture=lambda run: module("preprocessing_flags").capture(run.upstream, output=run.output), needs=REFERENCES),

    # The generated Rust tables under src/ match what the generators produce.
    Group("generated_regex_tables", check=lambda run: module("regex_unicode").check(run.modcache),
          needs=("go", "prometheus", "rustfmt")),
    Group("generated_histogram_bounds", check=lambda run: module("histogram_bounds").check(run.captured("histogram")),
          uses=("histogram",), needs=REFERENCES + ("rustfmt",)),
]

BY_NAME = {group.name: group for group in GROUPS}
PLACEHOLDER = re.compile(r"\{([^{}]*)\}")
PLACEHOLDERS = {"helpers": ("query", "kernel", "frontend", "protocol"), "go": ("modcache",),
                "prometheus": ("upstream", "oracle")}


def shared_variables(groups):
    """Pairs of groups whose functions read one variable: a loop variable bound late gives every row its last value.

    Bind such a value early, with a default argument or functools.partial.
    """
    owners, shared = {}, []
    for group in groups:
        if isinstance(group, Group):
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
        if isinstance(group, Group):
            assert callable(group.check), f"{group.name}: check is not callable"
            assert group.capture is None or callable(group.capture), f"{group.name}: capture is not callable"
            for name in group.uses:
                other = by_name.get(name)
                assert other and other.capture and other is not group, f"{group.name}: no capture named {name}"
                assert set(other.needs) <= set(group.needs), f"{group.name}: lacks the inputs of {other.name}"
            families = {family(by_name[name], by_name) for name in group.uses}
            assert len(families) <= 1, f"{group.name}: uses captures of several families {sorted(families)}"
            continue
        known = {"here", "output"} | {key for need in group.needs for key in PLACEHOLDERS.get(need, ())}
        for part, arguments in (("capture", group.capture[1:]), ("replay", group.replay[1:])):
            for key in PLACEHOLDER.findall(" ".join(arguments)):
                if key == "capture":
                    assert part == "replay" and group.capture, f"{group.name}: {{capture}} has no capture to name"
                elif key.startswith("capture:"):
                    other = by_name.get(key[8:])
                    assert other and other.capture and other is not group, f"{group.name}: no capture named {key[8:]}"
                    assert set(other.needs) <= set(group.needs), f"{group.name}: lacks the inputs of {other.name}"
                elif key == "page":
                    assert group.paged and part == "replay", f"{group.name}: {{page}} needs a paged replay"
                else:
                    assert key in known, f"{group.name}: unknown placeholder {{{key}}}"


def family(group, by_name=None):
    """The capture a group's tests hang on; a parallel run keeps a family in one worker."""
    by_name = BY_NAME if by_name is None else by_name
    if isinstance(group, Group):
        return family(by_name[group.uses[0]], by_name) if group.uses else group.name
    for arguments in (group.capture[1:], group.replay[1:]):
        for key in PLACEHOLDER.findall(" ".join(arguments)):
            if key.startswith("capture:"):
                return family(by_name[key[8:]], by_name)
    return group.name


check_table(GROUPS)
case_lists.known_differences()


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


def fill(toolbox, group, arguments, tmp_path, page_size=None):
    """Replace the placeholders in a script's arguments, running the captures they name."""
    values = toolbox.values(group.needs) | {"output": str(tmp_path), "page": str(page_size)}

    def value(match):
        key = match.group(1)
        if key == "capture":
            return str(captured(toolbox, group, tmp_path))
        if key.startswith("capture:"):
            return str(captured(toolbox, BY_NAME[key[8:]], tmp_path))
        return values[key]

    return [PLACEHOLDER.sub(value, argument) for argument in arguments]


def captured(toolbox, group, tmp_path):
    """The directory of a group's capture, made once per session."""
    if isinstance(group, Group):
        return toolbox.capture(group.name, lambda: group.capture(
            Run(toolbox, group, tmp_path, f"capture-{group.name}")), toolbox.run_root())
    script, *arguments = group.capture
    return toolbox.capture(group.name, lambda: toolbox.reported(script, fill(toolbox, group, arguments, tmp_path)),
                           scratch_root())


def rerun_hint(group, page_size):
    if page_size is None:
        test, pages = f"test_group[{group.name}]", ""
    else:
        test, pages = f"test_group_by_page_size[page{page_size}-{group.name}]", f" --promql-pages {page_size}"
    return (f"Run it again keeping the evidence: python3 -m pytest tests/promql-conformance/test_conformance.py "
            f"-k '{test}'{pages} --promql-keep")


def failure(group, verdict, failing, page_size, keep):
    """The message of a failed check: what failed, the counts, the evidence if the run keeps it, how to run it again."""
    where = group.name if page_size is None else f"{group.name} at page size {page_size}"
    shown = ", ".join(failing[:20]) + (f", and {len(failing) - 20} more" if len(failing) > 20 else "")
    lines = [f"{where}: {len(failing)} of {verdict.cases} cases fail: {shown}"]
    if verdict.summary:
        lines.append("summary: " + json.dumps(verdict.summary, default=str)[:4000])
    if verdict.evidence is not None and keep:
        lines.append(f"evidence: {verdict.evidence}")
    lines.append(rerun_hint(group, page_size))
    return "\n".join(lines)


def run_group(toolbox, group, tmp_path, properties, page_size=None):
    """Run one test of a group; a Group's counts go to `properties` (the test's JUnit properties)."""
    toolbox.need(*group.needs)
    if isinstance(group, Script):
        script, *arguments = group.replay
        toolbox.run(script, *fill(toolbox, group, arguments, tmp_path, page_size))
        return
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
        pytest.fail(f"{problem}\n{rerun_hint(group, page_size)}", pytrace=False)
    properties.extend((("cases", verdict.cases), ("failing", len(verdict.failing)),
                       ("bit_differences", len(verdict.bits))))
    failing = verdict.failing + (verdict.bits if group.strict_bits else ())
    if failing:
        message = failure(group, verdict, failing, page_size, toolbox.config.getoption("--promql-keep"))
        pytest.fail(toolbox.redact(message), pytrace=False)


@pytest.mark.parametrize("group", parameters(paged=True))
def test_group_by_page_size(toolbox, group, page_size, tmp_path, request):
    run_group(toolbox, group, tmp_path, request.node.user_properties, page_size)


@pytest.mark.parametrize("group", parameters(paged=False))
def test_group(toolbox, group, tmp_path, request):
    run_group(toolbox, group, tmp_path, request.node.user_properties)


REPLAYS = {}  # row name -> {page size: summary}, or the replay's failure as text


def replayed(toolbox, row, tmp_path):
    """Replay a list at every page size of this run, once: its reference is loaded and checked once."""
    if row.name not in REPLAYS:
        values = toolbox.values(REFERENCES)
        inputs = {name: captured(toolbox, BY_NAME[name], tmp_path) for name in row.inputs}
        # The evidence of this run lives in its scratch directory, removed at the end unless --promql-keep.
        scratch = re.sub(r"[^\w.-]", "_", row.name)
        reference = toolbox.capture(f"case list {row.name}", lambda: case_lists.capture(
            row, values["upstream"], values["oracle"], inputs, toolbox.scratch(f"list-{scratch}"))["capture"],
            toolbox.run_root())
        try:
            summaries = toolbox.call(lambda: case_lists.replay(
                row, reference, values["query"], values["oracle"], toolbox.config.promql_pages,
                toolbox.scratch(f"list-{scratch}-replay"), toolbox.config.getoption("--promql-keep")))
        except pytest.fail.Exception as failure:
            REPLAYS[row.name] = failure.msg
        else:
            REPLAYS[row.name] = {summary["page_size"]: summary for summary in summaries}
    if isinstance(REPLAYS[row.name], str):
        pytest.fail(REPLAYS[row.name], pytrace=False)
    return REPLAYS[row.name]


@pytest.mark.parametrize("row", [
    pytest.param(row, id=row.name, marks=[together(family(BY_NAME[row.inputs[0]]) if row.inputs else row.name)])
    for row in case_lists.ROWS])
def test_case_list(toolbox, row, page_size, tmp_path, request):
    toolbox.need(*REFERENCES)
    try:
        summary, problem = replayed(toolbox, row, tmp_path)[page_size], None
    except pytest.fail.Exception as error:
        summary, problem = None, error.msg
    if problem is not None:
        pytest.fail(f"{problem}\n{case_lists.rerun_hint(row.name, page_size)}", pytrace=False)
    request.node.user_properties.extend((("cases", summary["cases"]), ("failing", summary["failing"]),
                                         ("bit_differences", summary["bit_differences"])))
    if summary["varying"]:
        warnings.warn(f"{row.name} at page size {page_size}: the verdict of these cases changes with Prometheus's "
                      f"answer from one run to the next; record them under R in known_differences.json: "
                      f"{summary['varying']}", stacklevel=1)
    if "message" in summary:
        pytest.fail(summary["message"], pytrace=False)
