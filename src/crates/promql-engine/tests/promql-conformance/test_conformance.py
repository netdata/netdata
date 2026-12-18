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


def kernel(name, producer):
    """A kernel group: a Go capture from the module cache, compared through the kernel helper."""
    return Group(name, check=lambda run: module(name).check(run.captured(), run.helper("kernel"), output=run.output),
                 capture=lambda run: module(producer).capture(run.modcache, output=run.output), needs=REFERENCES)


def script_kernel(name, capture_tool, *capture_arguments, binary="{kernel}"):
    return Script(name, (f"{name}.py", "--capture", "{capture}", "--binary", binary),
                  (f"{capture_tool}.py", *(capture_arguments or ("--mod-cache", "{modcache}"))), needs=REFERENCES)


GROUPS = [
    # Prometheus's own test files: 2,243 eval commands, 21,442 requests.
    Group("upstream_inventory", check=lambda run: module("upstream_inventory").check(run.upstream),
          needs=("go", "prometheus")),
    Script("upstream_evaluation",
           ("query.py", "--capture", "{capture}", "--upstream", "{upstream}", "--oracle", "{oracle}",
            "--binary", "{query}", "--page-size", "{page}"),
           ("capture.py", "--upstream", "{upstream}", "--mod-cache", "{modcache}"), paged=True),
    Script("upstream_lexer", ("frontend.py", "--capture", "{capture:upstream_evaluation}", "--binary", "{frontend}")),
    Script("upstream_parser", ("parser.py", "--capture", "{capture:upstream_evaluation}", "--binary", "{frontend}")),

    # Frontend tables.
    Group("literals", check=lambda run: module("literals").check(run.helper("frontend")), needs=HELPERS),
    Script("parser_cases", ("parser_cases.py", "--binary", "{frontend}"), needs=TESTDATA),
    Script("float_literals", ("float_literals.py", "--binary", "{frontend}")),
    Script("float_text", ("float_text.py", "--mod-cache", "{modcache}", "--binary", "{frontend}")),
    script_kernel("regex_cases", "regex_capture", binary="{frontend}"),
    Script("histogram_annotations",
           ("histogram_annotations.py", "--reference", "{capture}", "--binary", "{frontend}"),
           ("histogram_annotations.py", "--capture", "--mod-cache", "{modcache}")),

    # Value kernels, compared one function at a time.
    kernel("histogram", "histogram_capture"),
    script_kernel("trim", "trim_capture"),
    script_kernel("histogram_functions", "histogram_functions_capture"),
    script_kernel("histogram_statistics", "histogram_statistics_capture"),
    script_kernel("numerical", "numerical_capture", "--histogram-capture", "{capture:histogram}"),
    Script("numerical_bits", ("numerical.py", "--capture", "{capture:numerical}", "--binary", "{kernel}",
                              "--strict-bits"), needs=REFERENCES),
    script_kernel("classic", "classic_capture"),
    Script("classic_mutation", ("classic_mutation.py", "--reference", "{capture:classic}", "--binary", "{kernel}"),
           needs=REFERENCES),
    Script("classic_replay", ("classic_replay.py", "--capture", "--mod-cache", "{modcache}", "--reference",
                              "{capture:classic}", "--binary", "{kernel}"), needs=REFERENCES),
    Script("go_sort", ("go_sort.py", "--binary", "{kernel}"), needs=GO),
    Script("selection_order", ("selection_order.py", "--reference", "{capture}", "--binary", "{kernel}"),
           ("selection_order.py", "--upstream", "{upstream}")),
    Script("ratio_sampler", ("ratio_sampler.py", "--reference", "{capture}", "--binary", "{kernel}"),
           ("ratio_sampler.py", "--capture", "--upstream", "{upstream}"), needs=REFERENCES),
    Script("portable_arithmetic",
           ("portable_arithmetic.py", "--reference", "{capture}", "--kernel", "{kernel}", "--query", "{query}",
            "--frontend", "{frontend}", "--page-size", "{page}"),
           ("portable_arithmetic.py", "--capture", "--upstream", "{upstream}"), paged=True, needs=REFERENCES),

    # Requests and protocol text with stored references.
    Group("precision", check=lambda run: module("precision").check(run.helper("query"), output=run.output),
          needs=HELPERS),
    Script("protocol_primitives", ("protocol_primitives.py", "--binary", "{protocol}"), needs=TESTDATA),
    Script("protocol_api_limits", ("protocol_primitives.py", "--binary", "{protocol}", "--reference",
                                   "{here}/api-limit-original.json"), needs=HELPERS),
    Script("testdata_digests", ("reference_json.py",), needs=TESTDATA),
    Script("netdata_composition", ("netdata_composition.py", "{query}", "--page-size", "{page}"), paged=True,
           needs=TESTDATA),
    Script("netdata_nesting", ("netdata_nesting.py", "{query}", "--page-size", "{page}"), paged=True,
           needs=TESTDATA),

    # Queries with a script of their own; the other query case lists are the rows of test_case_list below.
    Script("preprocessing_flags", ("preprocessing_flags.py", "--reference", "{capture}", "--binary", "{query}"),
           ("preprocessing_flags.py", "--capture", "--upstream", "{upstream}"), needs=REFERENCES),

    # The generated Rust tables under src/ match what the generators produce.
    Script("generated_regex_tables", ("regex_unicode.py", "--mod-cache", "{modcache}"),
           needs=("go", "prometheus", "rustfmt")),
    Script("generated_histogram_bounds", ("histogram_bounds.py", "--capture", "{capture:histogram}"),
           needs=REFERENCES + ("rustfmt",)),
]

BY_NAME = {group.name: group for group in GROUPS}
PLACEHOLDER = re.compile(r"\{([^{}]*)\}")
PLACEHOLDERS = {"helpers": ("query", "kernel", "frontend", "protocol"), "go": ("modcache",),
                "prometheus": ("upstream", "oracle")}


def check_table():
    """Reject a table entry that could only fail for a reason of its own making."""
    assert len(BY_NAME) == len(GROUPS), "test group names must be unique"
    for group in GROUPS:
        assert set(group.needs) <= set(INPUTS), f"{group.name}: unknown input in {group.needs}"
        if isinstance(group, Group):
            assert callable(group.check), f"{group.name}: check is not callable"
            assert group.capture is None or callable(group.capture), f"{group.name}: capture is not callable"
            for name in group.uses:
                other = BY_NAME.get(name)
                assert other and other.capture and other is not group, f"{group.name}: no capture named {name}"
                assert set(other.needs) <= set(group.needs), f"{group.name}: lacks the inputs of {other.name}"
            continue
        known = {"here", "output"} | {key for need in group.needs for key in PLACEHOLDERS.get(need, ())}
        for part, arguments in (("capture", group.capture[1:]), ("replay", group.replay[1:])):
            for key in PLACEHOLDER.findall(" ".join(arguments)):
                if key == "capture":
                    assert part == "replay" and group.capture, f"{group.name}: {{capture}} has no capture to name"
                elif key.startswith("capture:"):
                    other = BY_NAME.get(key[8:])
                    assert other and other.capture and other is not group, f"{group.name}: no capture named {key[8:]}"
                    assert set(other.needs) <= set(group.needs), f"{group.name}: lacks the inputs of {other.name}"
                elif key == "page":
                    assert group.paged and part == "replay", f"{group.name}: {{page}} needs a paged replay"
                else:
                    assert key in known, f"{group.name}: unknown placeholder {{{key}}}"


check_table()
case_lists.known_differences()


def family(group):
    """The capture a group's tests hang on; a parallel run keeps a family in one worker."""
    if isinstance(group, Group):
        return family(BY_NAME[group.uses[0]]) if group.uses else group.name
    for arguments in (group.capture[1:], group.replay[1:]):
        for key in PLACEHOLDER.findall(" ".join(arguments)):
            if key.startswith("capture:"):
                return family(BY_NAME[key[8:]])
    return group.name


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
        """A fresh directory for this capture or check in the run's scratch, removed at the end unless --promql-keep."""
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
            Run(toolbox, group, tmp_path, f"capture-{group.name}")))
    script, *arguments = group.capture
    return toolbox.capture(group.name, lambda: toolbox.reported(script, fill(toolbox, group, arguments, tmp_path)))


def rerun_hint(group, page_size):
    if page_size is None:
        test, pages = f"test_group[{group.name}]", ""
    else:
        test, pages = f"test_group_by_page_size[page{page_size}-{group.name}]", f" --promql-pages {page_size}"
    return (f"Run it again keeping the evidence: python3 -m pytest tests/promql-conformance/test_conformance.py "
            f"-k '{test}'{pages} --promql-keep")


def failure(group, verdict, failing, page_size):
    """The message of a failed check: what failed, the counts, where the evidence is and how to run it again."""
    where = group.name if page_size is None else f"{group.name} at page size {page_size}"
    shown = ", ".join(map(str, failing[:20])) + (f", and {len(failing) - 20} more" if len(failing) > 20 else "")
    lines = [f"{where}: {len(failing)} of {verdict.cases} cases fail: {shown}"]
    if verdict.summary:
        lines.append("summary: " + json.dumps(verdict.summary, default=str)[:4000])
    if verdict.evidence is not None:
        lines.append(f"evidence: {verdict.evidence} (removed when the run ends, unless --promql-keep)")
    lines.append(rerun_hint(group, page_size))
    return "\n".join(lines)


def run_group(toolbox, group, tmp_path, page_size=None):
    toolbox.need(*group.needs)
    if isinstance(group, Script):
        script, *arguments = group.replay
        toolbox.run(script, *fill(toolbox, group, arguments, tmp_path, page_size))
        return
    directory = f"group-{group.name}" + ("" if page_size is None else f"-page{page_size}")
    run = Run(toolbox, group, tmp_path, directory, page_size)
    verdict = toolbox.call(lambda: group.check(run))
    if not isinstance(verdict, Verdict):
        pytest.fail(f"{group.name}: the check returned {type(verdict).__name__}, not a Verdict", pytrace=False)
    failing = verdict.failing + (verdict.bits if group.strict_bits else ())
    if failing:
        pytest.fail(failure(group, verdict, failing, page_size), pytrace=False)


@pytest.mark.parametrize("group", parameters(paged=True))
def test_group_by_page_size(toolbox, group, page_size, tmp_path):
    run_group(toolbox, group, tmp_path, page_size)


@pytest.mark.parametrize("group", parameters(paged=False))
def test_group(toolbox, group, tmp_path):
    run_group(toolbox, group, tmp_path)


REPLAYS = {}  # row name -> {page size: summary}, or the replay's failure as text


def replayed(toolbox, row, tmp_path):
    """Replay a list at every page size of this run, once: its reference is loaded and checked once."""
    if row.name not in REPLAYS:
        values = toolbox.values(REFERENCES)
        inputs = {name: captured(toolbox, BY_NAME[name], tmp_path) for name in row.inputs}
        # The evidence of this run lives in its scratch directory, removed at the end unless --promql-keep.
        scratch = re.sub(r"[^\w.-]", "_", row.name)
        reference = toolbox.capture(f"case list {row.name}", lambda: case_lists.capture(
            row, values["upstream"], values["oracle"], inputs, toolbox.scratch(f"list-{scratch}"))["capture"])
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
def test_case_list(toolbox, row, page_size, tmp_path):
    toolbox.need(*REFERENCES)
    summary = replayed(toolbox, row, tmp_path)[page_size]
    if summary["varying"]:
        warnings.warn(f"{row.name} at page size {page_size}: the verdict of these cases changes with Prometheus's "
                      f"answer from one run to the next; record them under R in known_differences.json: "
                      f"{summary['varying']}", stacklevel=1)
    if "message" in summary:
        pytest.fail(summary["message"], pytrace=False)
