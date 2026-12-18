# SPDX-License-Identifier: GPL-3.0-or-later
"""Every conformance test group, driven through its capture and replay scripts.

A test group has a capture (run Prometheus, store what it answers) and a replay (give the same inputs to the Rust
engine through a helper program, compare the answers). Arguments name their inputs in braces:

    {query} {kernel} {frontend} {protocol}   the helper programs
    {upstream} {oracle} {modcache}           the pinned Prometheus sources, the oracle built from them, the Go cache
    {capture}                                the directory this group's capture reported
    {capture:NAME}                           the directory another group's capture reported
    {page}                                   the page size of this replay
    {output}                                 a fresh directory for this test
    {here}                                   this directory

The query case lists of `case_lists.py` are tested one list and page size at a time; a list passes when its failing
cases are exactly those recorded in `known_differences.json`, whose "classes" object describes each kind of difference.

A group listed with `broken` is expected to fail, for the reason given and with the `symptom` given: a regular
expression that must match what the failing script printed (for a comparison, its exact number of failing cases).
Any other failure of the group is a real failure. When
the group starts passing, the run fails until the marker is removed, so a fix cannot leave it behind.
"""
from dataclasses import dataclass
import json
import re
import warnings

import pytest

import case_lists
from conftest import INPUTS, KnownFailure, ScriptFailed, together

HELPERS = ("helpers",)
GO = ("helpers", "go")
PROMETHEUS = ("helpers", "go", "prometheus")
TESTDATA = ("helpers", "testdata")
REFERENCES = PROMETHEUS + ("testdata",)

STALE_FAULTS = ("its storage-fault cases follow Prometheus's Seek and Next calls; the storage interface they were "
                "written for was replaced by point cursors, so the faults no longer fire where expected")
ORACLE_DIGEST = ("it pins the SHA-256 of the oracle binary, which embeds the build paths and the git revision and "
                 "so differs on every machine")
REMOVED_SOURCES = "it hashes engine source files that were removed with the legacy evaluators"
SELECTION = ("the engine answers 'does not cover this expression' for scalar(<range function>(v[d] @ t)) as the "
             "parameter; count_values's 64-bit hash rule reaches these operators; an aggregation over a vector fixed "
             "in time is evaluated at every step; some storage-fault cases are stale; the script also fails instant "
             "answers whose rows only come in another order; and Prometheus's own answer to {} cases changes from "
             "one capture to the next (Go map order), so the failure count is a range")


def failing(count, unsupported=0):
    """The summary a comparison prints when exactly this many cases fail. A different count is a real failure.

    count is a number, or a (low, high) range when Prometheus's own answers vary between captures. A summary that
    also counts "unsupported" answers must show exactly that many.
    """
    counts = "|".join(map(str, range(count[0], count[1] + 1))) if isinstance(count, tuple) else str(count)
    return rf'"(failures|failed)": ({counts})(, "unsupported": {unsupported}\b|(?!\d|, "unsupported"))'


@dataclass(frozen=True)
class Group:
    name: str
    replay: tuple          # script, then its arguments
    capture: tuple = ()    # script, then its arguments; run once per session
    paged: bool = False    # replay once per page size, with {page}
    needs: tuple = PROMETHEUS
    broken: str = ""       # why the group is expected to fail
    symptom: str = ""      # what the failing script prints when it fails for that reason


def calls(script, *extra, capture=("--capture", "--upstream", "{upstream}"), name=None, **options):
    """The common shape of a query group: capture through the original sources, replay by page size."""
    options.setdefault("needs", REFERENCES)
    return Group(name or script, (f"{script}.py", "--reference", "{capture}", "--binary", "{query}", *extra,
                                  "--page-size", "{page}"),
                 (f"{script}.py", *extra, *capture), paged=True, **options)


def kernel(name, capture_tool, *capture_arguments, binary="{kernel}"):
    return Group(name, (f"{name}.py", "--capture", "{capture}", "--binary", binary),
                 (f"{capture_tool}.py", *(capture_arguments or ("--mod-cache", "{modcache}"))), needs=REFERENCES)


GROUPS = [
    # Prometheus's own test files: 2,243 eval commands, 21,442 requests.
    Group("upstream_inventory", ("upstream_inventory.py", "--upstream", "{upstream}"), needs=("go", "prometheus")),
    Group("upstream_evaluation",
          ("query.py", "--capture", "{capture}", "--upstream", "{upstream}", "--oracle", "{oracle}",
           "--binary", "{query}", "--page-size", "{page}"),
          ("capture.py", "--upstream", "{upstream}", "--mod-cache", "{modcache}"), paged=True),
    Group("upstream_lexer", ("frontend.py", "--capture", "{capture:upstream_evaluation}", "--binary", "{frontend}")),
    Group("upstream_parser", ("parser.py", "--capture", "{capture:upstream_evaluation}", "--binary", "{frontend}")),

    # Frontend tables.
    Group("literals", ("literals.py", "--binary", "{frontend}"), needs=HELPERS),
    Group("parser_cases", ("parser_cases.py", "--binary", "{frontend}"), needs=TESTDATA),
    Group("float_literals", ("float_literals.py", "--binary", "{frontend}")),
    Group("float_text", ("float_text.py", "--mod-cache", "{modcache}", "--binary", "{frontend}")),
    kernel("regex_cases", "regex_capture", binary="{frontend}"),
    Group("histogram_annotations",
          ("histogram_annotations.py", "--reference", "{capture}", "--binary", "{frontend}"),
          ("histogram_annotations.py", "--capture", "--mod-cache", "{modcache}")),

    # Value kernels, compared one function at a time.
    kernel("histogram", "histogram_capture"),
    kernel("trim", "trim_capture"),
    kernel("histogram_functions", "histogram_functions_capture"),
    kernel("histogram_statistics", "histogram_statistics_capture"),
    kernel("numerical", "numerical_capture", "--histogram-capture", "{capture:histogram}"),
    Group("numerical_bits", ("numerical.py", "--capture", "{capture:numerical}", "--binary", "{kernel}",
                             "--strict-bits"), needs=REFERENCES),
    kernel("classic", "classic_capture"),
    Group("classic_mutation", ("classic_mutation.py", "--reference", "{capture:classic}", "--binary", "{kernel}"),
          needs=REFERENCES),
    Group("classic_replay", ("classic_replay.py", "--capture", "--mod-cache", "{modcache}", "--reference",
                             "{capture:classic}", "--binary", "{kernel}"), needs=REFERENCES),
    Group("go_sort", ("go_sort.py", "--binary", "{kernel}"), needs=GO),
    Group("selection_order", ("selection_order.py", "--reference", "{capture}", "--binary", "{kernel}"),
          ("selection_order.py", "--upstream", "{upstream}")),
    Group("ratio_sampler", ("ratio_sampler.py", "--reference", "{capture}", "--binary", "{kernel}"),
          ("ratio_sampler.py", "--capture", "--upstream", "{upstream}"), needs=REFERENCES),
    Group("portable_arithmetic",
          ("portable_arithmetic.py", "--reference", "{capture}", "--kernel", "{kernel}", "--query", "{query}",
           "--frontend", "{frontend}", "--page-size", "{page}"),
          ("portable_arithmetic.py", "--capture", "--upstream", "{upstream}"), paged=True, needs=REFERENCES),

    # Requests and protocol text with stored references.
    Group("precision", ("precision.py", "--binary", "{query}"), needs=HELPERS),
    Group("protocol_primitives", ("protocol_primitives.py", "--binary", "{protocol}"), needs=TESTDATA),
    Group("protocol_api_limits", ("protocol_primitives.py", "--binary", "{protocol}", "--reference",
                                  "{here}/api-limit-original.json"), needs=HELPERS),
    Group("testdata_digests", ("reference_json.py",), needs=TESTDATA),
    Group("netdata_composition", ("netdata_composition.py", "{query}", "--page-size", "{page}"), paged=True,
          needs=TESTDATA),
    Group("netdata_nesting", ("netdata_nesting.py", "{query}", "--page-size", "{page}"), paged=True, needs=TESTDATA),

    # Queries with their own case lists.
    calls("mad_calls"),
    calls("unvisited_matrix_calls"),
    calls("output_label_calls"),
    calls("scalar_trim_calls"),
    calls("temporary_quantile_calls"),
    *(calls("native_matrix_calls", "--panel", panel, name=f"native_matrix_calls[{panel}]")
      for panel in ("unvisited-primary", "native-valid", "native-checked", "native-notes", "matrix-copy",
                    "instant-copy", "native-recovery")),
    *(calls("native_matrix_calls", "--panel", panel, name=f"native_matrix_calls[{panel}]", symptom=failing(count),
            broken="Prometheus evaluates an aggregation over a vector fixed in time (v @ t) once, parameter "
            "included; the engine evaluates the parameter at every step and rejects a range selector in it" + more)
      for panel, count, more in (
          ("unvisited-supplement", 325, "; the engine also accepts anchored and smoothed selectors over native "
           "histograms, and reports a different selector's error when storage faults are injected"),
          ("unvisited-phases", 128, ""))),
    calls("logical_bucket_calls", capture=("--upstream", "{upstream}")),
    Group("preprocessing_flags", ("preprocessing_flags.py", "--reference", "{capture}", "--binary", "{query}"),
          ("preprocessing_flags.py", "--capture", "--upstream", "{upstream}"), needs=REFERENCES),
    calls("cursor_calls", broken=STALE_FAULTS, symptom=failing(6)),
    calls("temporal_quantile_calls", broken=STALE_FAULTS, symptom=failing(4)),
    calls("matrix_reader_calls", "--roster", "zero", name="matrix_reader_calls[zero]"),
    *(calls("matrix_reader_calls", "--roster", roster, name=f"matrix_reader_calls[{roster}]", broken=STALE_FAULTS,
            symptom=failing(count)) for roster, count in (("ordinary", 250), ("clipped", 88), ("timestamp", 28))),
    calls("count_values_calls", symptom=failing(10),
          broken=STALE_FAULTS + "; and count_values treats label sets that share one 64-bit hash as duplicates, "
          "which differs from Prometheus"),
    calls("scheduled_selector_calls", symptom="canonical row order differs",
          broken="the engine returns two series where Prometheus merges series that end with the same labels at "
          "different times, and keeps a __name__ written by a label function through later arithmetic"),
    calls("plural_histogram", symptom=failing(4),
          broken="the engine drops the annotations when histogram_quantiles fails on an empty destination label "
          "name"),
    calls("topk_calls", symptom=failing((176, 197), unsupported=40), broken=SELECTION.format(21)),
    calls("quantile_aggregate_calls", symptom=failing((123, 125), unsupported=20), broken=SELECTION.format(2)),
    calls("limit_calls", "--sampler-reference", "{capture:ratio_sampler}", symptom=failing((323, 328), unsupported=20),
          broken=SELECTION.format(5)),
    calls("info_calls", capture=("--capture", "--upstream", "{upstream}", "--oracle", "{oracle}"),
          symptom="canonical original query binary changed", broken=ORACLE_DIGEST),
    calls("histogram_calls", capture=("--capture", "--upstream", "{upstream}", "--oracle", "{oracle}"),
          symptom="canonical original query binary changed", broken=ORACLE_DIGEST),
    calls("default_profile_calls", "--builtin-capture", "{capture:upstream_evaluation}", "--upstream", "{upstream}",
          capture=("--capture",), symptom="query/dataset/fault roster changed",
          broken="it pins a digest of inputs whose series order changes between captures"),
    Group("streaming_identity_calls", ("streaming_identity_calls.py", "--oracle", "{oracle}", "--binary", "{query}",
                                       "--output", "{output}"), symptom="pinned query oracle hash differs",
          broken=ORACLE_DIGEST),
    Group("streaming_chain_calls", ("streaming_chain_calls.py", "--oracle", "{oracle}", "--binary", "{query}",
                                    "--output", "{output}"), symptom=r"forward_range\.rs",
          broken=REMOVED_SOURCES),
    Group("streaming_numeric_calls", ("streaming_numeric_calls.py", "--oracle", "{oracle}", "--binary", "{query}",
                                      "--output", "{output}"), symptom=r"forward_range\.rs",
          broken=REMOVED_SOURCES),

    # The generated Rust tables under src/ match what the generators produce.
    Group("generated_regex_tables", ("regex_unicode.py", "--mod-cache", "{modcache}"),
          needs=("go", "prometheus", "rustfmt")),
    Group("generated_histogram_bounds", ("histogram_bounds.py", "--capture", "{capture:histogram}"),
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
        assert bool(group.broken) == bool(group.symptom), f"{group.name}: broken and symptom go together"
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
    for arguments in (group.capture[1:], group.replay[1:]):
        for key in PLACEHOLDER.findall(" ".join(arguments)):
            if key.startswith("capture:"):
                return family(BY_NAME[key[8:]])
    return group.name


def parameters(paged):
    return [pytest.param(group, id=group.name,
                         marks=[together(family(group)),
                                *([pytest.mark.xfail(strict=True, raises=KnownFailure, reason=group.broken)]
                                  if group.broken else [])])
            for group in GROUPS if group.paged == paged]


def fill(toolbox, group, arguments, tmp_path, page_size=None):
    """Replace the placeholders in a group's arguments, running the captures they name."""
    values = toolbox.values(group.needs) | {"output": str(tmp_path), "page": str(page_size)}

    def value(match):
        key = match.group(1)
        if key == "capture":
            return captured(toolbox, group, tmp_path)
        if key.startswith("capture:"):
            return captured(toolbox, BY_NAME[key[8:]], tmp_path)
        return values[key]

    return [PLACEHOLDER.sub(value, argument) for argument in arguments]


def captured(toolbox, group, tmp_path):
    script, *arguments = group.capture
    return toolbox.capture(group.name, script, lambda: fill(toolbox, group, arguments, tmp_path))


def replay(toolbox, group, tmp_path, page_size=None):
    toolbox.need(*group.needs)
    script, *arguments = group.replay
    try:
        toolbox.run(script, *fill(toolbox, group, arguments, tmp_path, page_size))
    except ScriptFailed as failure:
        if group.broken and re.search(group.symptom, failure.output):
            raise KnownFailure(str(failure), pytrace=False) from None
        raise


@pytest.mark.parametrize("group", parameters(paged=True))
def test_group_by_page_size(toolbox, group, page_size, tmp_path):
    replay(toolbox, group, tmp_path, page_size)


@pytest.mark.parametrize("group", parameters(paged=False))
def test_group(toolbox, group, tmp_path):
    replay(toolbox, group, tmp_path)


REPLAYS = {}  # row name -> ({page size: summary}, the replay's ScriptFailed or None)


def replayed(toolbox, row, tmp_path):
    """Replay a list at every page size of this run, once: one process loads and checks its reference once."""
    if row.name not in REPLAYS:
        values = toolbox.values(REFERENCES)
        inputs = [f"--input={name}={captured(toolbox, BY_NAME[name], tmp_path)}" for name in row.inputs]
        # The evidence of this run lives in its scratch directory, removed at the end unless --promql-keep.
        scratch = re.sub(r"[^\w.-]", "_", row.name)
        capture = toolbox.capture(f"case list {row.name}", "case_lists.py", lambda: [
            "--capture", row.name, "--upstream", values["upstream"], *inputs,
            "--output", str(toolbox.scratch(f"list-{scratch}"))])
        arguments = ["--replay", row.name, "--reference", capture, "--binary", values["query"], "--oracle",
                     values["oracle"], "--page-size", ",".join(map(str, toolbox.config.promql_pages)),
                     "--output", str(toolbox.scratch(f"list-{scratch}-replay")),
                     *(["--keep"] if toolbox.config.getoption("--promql-keep") else [])]
        failure = None
        try:
            output = toolbox.run("case_lists.py", *arguments)
        except ScriptFailed as error:
            # An unexpected verdict exits 1 after printing every page's summary; a page without one is a crash.
            output, failure = error.output, error
        summaries = [json.loads(line) for line in output.splitlines() if line.startswith('{"list": ')]
        REPLAYS[row.name] = ({summary["page_size"]: summary for summary in summaries}, failure)
    summaries, failure = REPLAYS[row.name]
    return summaries, failure


@pytest.mark.parametrize("row", [
    pytest.param(row, id=row.name, marks=[together(family(BY_NAME[row.inputs[0]]) if row.inputs else row.name)])
    for row in case_lists.ROWS])
def test_case_list(toolbox, row, page_size, tmp_path):
    toolbox.need(*REFERENCES)
    summaries, failure = replayed(toolbox, row, tmp_path)
    if page_size not in summaries:
        raise failure or ScriptFailed(f"case_lists.py printed no summary for page size {page_size}")
    summary = summaries[page_size]
    if summary["varying"]:
        warnings.warn(f"{row.name} at page size {page_size}: the verdict of these cases changes with Prometheus's "
                      f"answer from one run to the next; record them under R in known_differences.json: "
                      f"{summary['varying']}", stacklevel=1)
    if "message" in summary:
        pytest.fail(summary["message"], pytrace=False)
