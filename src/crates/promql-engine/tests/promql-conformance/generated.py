#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Compare the engine with Prometheus on generated queries, beyond the case list `generated`.

    generated.py --seed 3 --cases 500000      cases 3:0 to 3:499999
    generated.py --case 3:1234                one case: the query, both answers, and a smaller case that fails alike

A long run prints how many failures each recorded class covers (known_differences.json, "difference" and "request"),
and then every other kind of failure with a shrunk case. It exits 1 when a failure belongs to no recorded class and
does not come and go. README.md, "Generated queries", tells how a finding becomes a permanent case. It finds the
oracle and the pinned Go as the conformance run does.
"""
import argparse
import base64
from collections import Counter, defaultdict
from dataclasses import dataclass
import functools
import multiprocessing
import os
from pathlib import Path
import re
import struct
import subprocess
import sys
import tempfile
import time

import layout

# conftest does this for a test run; the modules below need it when this file is the program.
layout.importable()

from build import scratch_root  # noqa: E402
import case_lists  # noqa: E402
from compare import difference  # noqa: E402
from difference import about_rows, covers, described, request_text  # noqa: E402
import generated_cases  # noqa: E402
from generated_data import DATASETS, STALE  # noqa: E402
from query import result_base64  # noqa: E402
from refresh import inputs  # noqa: E402
import shrink  # noqa: E402

ROW = case_lists.BY_NAME["generated"]
PAGE = ROW.page_sizes[0]
CHUNK = 1000
# How many failures with one description are shrunk: one description may have several causes.
EXAMPLES = 4
# How a failure in the sample statistics alone is described.
SAMPLES = {"total_queryable_samples": "total samples", "samples_read": "samples read"}


@dataclass(frozen=True)
class Engines:
    """The two programs, and the scratch directory of their files."""
    oracle: Path
    helper: Path
    scratch: Path


@dataclass(frozen=True)
class Compared:
    answer: dict        # Prometheus's
    outcome: dict       # the engine's, as the helper gives it
    parts: list         # how they differ (difference.described, or of SAMPLES); empty when they do not
    varies: bool        # Prometheus's own answer changes too much to judge the case, so it counts as no failure
    samples: dict       # {part: the figure of both} of the sample statistics, when only they differ


def compared(rows, engines, recheck=True):
    """{id: Compared} of some cases, by the rules of the case lists. Without `recheck` no case is said to vary.

    When Prometheus gives several answers with different rows (it breaks ties by the order of a Go map), and the
    engine's rows fit none of those seen, the rows are not judged: the engine may have found one more answer.

    A case that Prometheus never answers is left out: its changes() and resets() loop for ever over a series that has
    a float and a histogram at one time.
    """
    try:
        return _compared(rows, engines, recheck, seconds=5 + len(rows) // 20)
    except subprocess.TimeoutExpired:
        if len(rows) == 1:
            return {}
        middle = len(rows) // 2
        return compared(rows[:middle], engines, recheck) | compared(rows[middle:], engines, recheck)


def _compared(rows, engines, recheck, seconds):
    with tempfile.TemporaryDirectory(dir=engines.scratch, prefix="cases-") as task:
        task, statistics, varying = Path(task), {}, set()
        answers = case_lists.ask_oracle(engines.oracle, rows, task, statistics, seconds)
        case_lists.checked_results({"schema_version": 1, "results": list(answers.values())})
        outcomes = {outcome["id"]: outcome for outcome in case_lists.run_helper(engines.helper, rows, PAGE, task)}
        judge = case_lists.Judge(ROW, rows, answers, engines.oracle, task)
        failing, report = judge.failing(answers, outcomes)
        parts = {ident: described(answers[ident], outcomes[ident], report["semantic_failures"].get(ident, ()))
                 for ident in failing}
        if recheck and failing:
            again = case_lists.Recheck(answers, case_lists.oracle_asker(engines.oracle, rows, task, seconds))
            varying = again.varying(sorted(failing), judge, outcomes)
            for ident in failing - varying:
                first, *others = again.known(ident)
                ordered = case_lists.order(ROW, judge.by_id[ident]["request"])
                if any(difference(first, other, ordered=ordered)[0] for other in others):
                    parts[ident] = [part for part in parts[ident] if not about_rows(part)]
            varying |= {ident for ident in failing if not parts[ident]}
    _, differences = case_lists.statistics_verdict(ROW, rows, answers, statistics, outcomes, failing, varying, {}, {},
                                                   {})
    samples = {one["id"]: {SAMPLES[figure]: [side and side[case_lists.STATISTICS.index(figure)]
                                             for side in (one["prometheus"], one["engine"])]
                           for figure in one["figures"]} for one in differences}
    parts |= {ident: list(figures) for ident, figures in samples.items()} | dict.fromkeys(varying, [])
    return {ident: Compared(answers[ident], outcomes[ident], parts.get(ident, []), ident in varying,
                            samples.get(ident)) for ident in answers}


def class_of(parts, request):
    """The recorded class that covers a failure, or None."""
    entries = case_lists.descriptions(statistics=set(parts) <= set(SAMPLES.values()))
    text = request_text(request, request["query"])
    return next((name for name, entry in entries.items() if covers(entry, parts, text)), None)


def run_chunk(engines, seed, numbers):
    """(How many cases are not judged, [(number, request, parts)] of the failures) of some cases of a long run."""
    rows = [generated_cases.case(seed, number) for number in numbers]
    try:
        found = compared(rows, engines)
    except Exception as error:
        raise RuntimeError(f"cases {seed}:{numbers[0]} to {seed}:{numbers[-1]}: {error}") from error
    results = [(number, case["request"], found.get(case["request"]["id"])) for number, case in zip(numbers, rows)]
    return (sum(result is None or result.varies for _, _, result in results),
            [(number, request, result.parts) for number, request, result in results if result and result.parts])


def shrunk(engines, seed, number, parts):
    """The case made smaller while it fails with the same `parts`; None when it does not fail so every time."""
    tree, request, dataset = generated_cases.parts(seed, number)
    request = {key: value for key, value in request.items() if key not in ("id", "query")}
    unanswered = set()

    def alike(states):
        rows = [case for case in (as_case(state, str(at)) for at, state in enumerate(states))
                if case["request"]["query"] not in unanswered]
        found = compared(rows, engines, recheck=False) if rows else {}
        # To wait for one of these again would take minutes.
        unanswered.update(case["request"]["query"] for case in rows if case["request"]["id"] not in found)
        # Rows that change with Prometheus's answer may come on top.
        return [int(ident) for ident, result in found.items() if set(parts) <= set(result.parts)]

    def fails(states):
        # Prometheus's answer to some queries changes from run to run; such a state is no reduction.
        times = case_lists.RECHECKS
        return next(([at] for at in sorted(alike(states)) if len(alike([states[at]] * times)) == times), [])

    state = (tree, request, DATASETS[dataset].wire["series"])
    return as_case(shrink.shrink(state, fails), f"{seed}:{number}") if fails([state]) else None


def as_case(state, ident):
    tree, request, series = state
    return {"request": {"id": ident, "query": str(tree)} | request, "faults": {},
            "dataset": {"schema_version": 1, "series": series}}


def shrink_job(engines, seed, job):
    number, parts = job
    case = shrunk(engines, seed, number, parts)
    return number, parts, case, case and case_text(case, compared([case], engines)[case["request"]["id"]])


# The text of a case and its answers.

def _value(raw):
    """A value of a point: the bits of a float, or a field of a histogram."""
    if isinstance(raw, list):
        return "/".join(map(_value, raw))
    if isinstance(raw, dict):       # a span of buckets
        return f"{raw['Offset']}+{raw['Length']}"
    if isinstance(raw, str):
        return "stale" if raw == STALE else f"{struct.unpack('>d', bytes.fromhex(raw))[0]:.12g}"
    return str(raw)


def _point(point):
    value = point.get(point["kind"])
    if isinstance(value, dict):
        value = "{" + " ".join(f"{key}={_value(item)}" for key, item in value.items() if item) + "}"
    else:
        value = repr(_text(value)) if point["kind"] == "string" else _value(value)
    start = f" (start {point['start_time_ms'] / 1000:.12g})" if point.get("start_time_ms") else ""
    return f"{value}@{point['time_ms'] / 1000:.12g}{start}"


def _text(value):
    return base64.b64decode(value or "").decode(errors="replace")


def _rows(rows):
    for row in rows:
        labels = ", ".join(f'{_text(label["name"])}="{_text(label["value"])}"' for label in row["labels"])
        yield f"{{{labels}}} " + " ".join(map(_point, row["points"]))


def _answer(result):
    if result["kind"] == "error":
        yield "error: " + _text(result["error"]["message"])
    else:
        yield from _rows(result["rows"]) if result["rows"] else ["no rows"]
    for kind in ("warnings", "infos"):
        yield from (_text(text) for text in result[kind])


def case_text(case, result, data=True):
    """The case in words, with both answers and how they differ."""
    request, outcome = case["request"], result.outcome
    lines = [request["query"],
             ", ".join(f"{key}={value}" for key, value in request.items() if key not in ("id", "query"))]
    if data:
        lines += ["data:", *("  " + row for row in _rows(case["dataset"]["series"]))]
    lines += ["Prometheus:", *("  " + line for line in _answer(result.answer))]
    if result.parts:
        if "stopped" in outcome:
            lines += ["engine: stopped", *("  " + line for line in outcome["stopped"].splitlines()[:3])]
        elif "result" in outcome and not result.parts[0].startswith("malformed"):
            lines += ["engine:", *("  " + line for line in _answer(result_base64(outcome["result"])))]
        for part, figures in (result.samples or {}).items():
            lines.append("{}: Prometheus {}, engine {}".format(part, *figures))
        lines += ["difference: " + "; ".join(result.parts),
                  f"recorded class: {class_of(result.parts, request) or 'none'}"]
    else:
        lines.append("not judged: Prometheus's answer changes" if result.varies else "engine: the same")
    return "\n".join(lines)


def one_case(engines, seed, number):
    """Print one case and its smaller form; whether it passes or belongs to a recorded class."""
    case, (_, _, dataset) = generated_cases.case(seed, number), generated_cases.parts(seed, number)
    result = compared([case], engines).get(f"{seed}:{number}")
    if result is None:
        print(f"{seed}:{number}, dataset {dataset}\n{case['request']['query']}\nPrometheus gives no answer")
        return True
    print(f"{seed}:{number}, dataset {dataset}\n{case_text(case, result, data=False)}", flush=True)
    if not result.parts:
        return True
    _, _, _, text = shrink_job(engines, seed, (number, result.parts))
    print(f"\nshrunk:\n{text}" if text else "\nit does not fail in this way every time")
    return class_of(result.parts, case["request"]) is not None


def _form(query):
    """A query without its numbers, names and strings: shrunk failures of one form most likely have one cause."""
    return re.sub(r"\b\d[\w.]*", "#", re.sub(r'"[^"]*"', "_", query))


def search(engines, seed, numbers, workers):
    """Run many cases and print what they show; whether every steady failure belongs to a recorded class."""
    began, covered, others, varying, done = time.monotonic(), Counter(), defaultdict(list), 0, 0
    chunks = [numbers[at:at + CHUNK] for at in range(0, len(numbers), CHUNK)]
    # The default way to start a worker depends on the Python version; this one copies no thread or lock.
    with multiprocessing.get_context("spawn").Pool(workers) as pool:
        for changing, failures in pool.imap_unordered(functools.partial(run_chunk, engines, seed), chunks):
            varying, done = varying + changing, done + 1
            for number, request, parts in failures:
                name = class_of(parts, request)
                if name:
                    covered[name] += 1
                else:
                    others[tuple(parts)].append((len(request["query"]), number))
            if done % 50 == 0:
                print(f"{done} of {len(chunks)} chunks, {time.monotonic() - began:.0f} s, "
                      f"{sum(map(len, others.values()))} failures outside the classes", file=sys.stderr, flush=True)
        jobs = [(number, list(parts)) for parts, found in others.items() for _, number in sorted(found)[:EXAMPLES]]
        forms = {}
        for number, parts, case, text in pool.imap_unordered(functools.partial(shrink_job, engines, seed), jobs):
            form = (tuple(parts), _form(case["request"]["query"]) if case else "")
            if form not in forms or case and len(text) < len(forms[form][1]):
                forms[form] = (number, text)
    print(f"{len(numbers)} cases of seed {seed} in {time.monotonic() - began:.0f} s; "
          f"{varying} not judged, because Prometheus's answer changes or never comes")
    for name, count in sorted(covered.items()):
        print(f"class {name}: {count} failures")
    steady = {parts for parts, form in forms if form}
    for parts, found in sorted(others.items()):
        print(f"\nNO CLASS, {len(found)} failures ({min(EXAMPLES, len(found))} shrunk): {'; '.join(parts)}")
        for (of, _), (number, text) in sorted(forms.items()):
            if of == parts:
                print(f"\n--- {seed}:{number}\n{text or 'it does not fail in this way every time'}")
    # A failure that comes and goes is chance, but only the shrunk ones were asked again.
    return not any(parts in steady or len(found) > EXAMPLES for parts, found in others.items())


def case_id(text):
    if not re.fullmatch(r"\d+:\d+", text):
        raise argparse.ArgumentTypeError(f"{text!r} is not SEED:NUMBER, for example 3:1234")
    return tuple(map(int, text.split(":")))


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    what = parser.add_mutually_exclusive_group(required=True)
    what.add_argument("--seed", type=int, help="the seed of a long run")
    what.add_argument("--case", metavar="SEED:NUMBER", type=case_id,
                      help="ask both engines about one case, and shrink it")
    parser.add_argument("--cases", type=int, default=100000,
                        help="how many cases a long run has (default: %(default)s)")
    parser.add_argument("--workers", type=int, default=len(os.sched_getaffinity(0)),
                        help="processes, of about 100 MB each (default: the usable CPUs)")
    parser.add_argument("--helpers", help="a directory with built helper programs (default: build them with cargo)")
    options = parser.parse_args()
    found = inputs("helpers", "prometheus", helpers=options.helpers)
    # Many oracles run side by side, and a garbage collector with a thread for each CPU slows all of them down.
    os.environ["GOMAXPROCS"] = "1"
    with tempfile.TemporaryDirectory(dir=scratch_root(), prefix="generated-") as scratch:
        engines = Engines(found["prometheus"]["oracle"], found["helpers"]["query"], Path(scratch))
        if options.case:
            known = one_case(engines, *options.case)
        else:
            known = search(engines, options.seed, range(options.cases), options.workers)
    sys.exit(0 if known else 1)


if __name__ == "__main__":
    main()
