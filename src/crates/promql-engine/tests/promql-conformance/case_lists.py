#!/usr/bin/env python3
"""One table of query case lists: capture Prometheus's answers, replay them against the query helper.

Each row names a case list (a module, its producer functions and their arguments) and how its answers are compared.
A capture asks the oracle's `--cases` mode (`cursor_calls.capture`) for every case of a row. A replay gives the
cases the capture holds to the query helper at one page size and compares the answers; the producers run only at
capture time. The replay passes when its failing ids equal the ids recorded for the row in `known_differences.json`,
apart from class R (cases whose verdict changes with Prometheus's answer from run to run, left out of the verdict).
The "classes" object of that file describes every class of difference it records.

    case_lists.py --list
    case_lists.py --capture NAME --upstream DIR --oracle ORACLE [--input NAME=DIR] [--output DIR]
    case_lists.py --replay NAME --reference DIR --binary HELPER --oracle ORACLE --page-size N[,N...] [--output DIR]
                  [--keep]

A failing id is a case whose answer differs, a case the helper answers "unsupported", and, for a row with
`strict_bits`, a case with a paired binary64 difference.
"""
import argparse
import base64
import hashlib
import json
import subprocess
import tempfile
import time
from collections import Counter
from dataclasses import dataclass
from copy import deepcopy
from importlib import import_module
from inspect import isgenerator
from pathlib import Path
from typing import Callable

import cursor_calls
from build import directory, scratch_root
from compare import checked_results
from query import checked_candidate_ids, dataset_hex, qualify_outputs, request_hex

HERE = Path(__file__).resolve().parent
KNOWN = HERE / "known_differences.json"
# How often, at most, a differing id is asked again before it counts as a real change (see recheck).
RECHECKS = 24


@dataclass(frozen=True)
class Row:
    name: str
    module: str
    producers: tuple
    # Arguments for every producer, from the named inputs (other captures) the row needs, and "upstream", the
    # Prometheus sources of the capture.
    arguments: Callable = lambda inputs: ()
    inputs: tuple = ()
    # Row order counts for range results always; True or a predicate on the request extends it to instant results.
    ordered: object = False
    # True or False for every case, or "analyze": the oracle's own analysis of each expression decides.
    exact_numeric: object = "analyze"
    strict_bits: bool = False
    construction_errors: bool = True
    validator: Callable = None          # replaces the result check of a capture (raw payloads, reference checks)
    comparator: Callable = None         # (cases, expected, outcomes) -> report shaped like qualify_outputs
    # The later producers take the first one's cases as `seed` instead of producing them again.
    seeded: bool = False


def matrix_panel(panel):
    import native_matrix_calls

    validators = {}

    def validator(document):
        # Building a panel's validator produces its cases; every case_lists.py process would pay for all nine.
        if panel not in validators:
            validators[panel] = native_matrix_calls.result_validator(panel)
        return validators[panel](document)

    return dict(validator=validator,
                comparator=lambda cases, expected, outcomes: native_matrix_calls.qualify_outcomes(
                    cases, expected, outcomes, panel))


def sampler(inputs):
    import ratio_sampler

    return ratio_sampler.load_reference(inputs["ratio_sampler"])


def checked_answers(module):
    """The validator a case module declares: checks of Prometheus's answers that the list was built around."""
    def validate(document):
        return import_module(module).checked_answers(document)

    return validate


def default_profile(inputs):
    return inputs["upstream_evaluation"], inputs["upstream"]


def mad_order(request):
    import mad_cases

    return mad_cases.ordered(request)


def scheduled_order(request):
    # Prometheus assembles these eight results from a Go map, so their row order changes from run to run.
    return not request["id"].startswith("scheduled:projection:") or not request["id"].endswith(":fold")


# Lists that a dedicated script ran before this table keep its strictness: exact numbers, paired bits and row order.
# Prometheus builds an instant result in a fixed order (groups by their first series present, topk and bottomk by
# value), so these rows compare it. Rows that set ordered=False compare row order only where upstream's tests do.
SCRIPTED = dict(ordered=True, exact_numeric=True, strict_bits=True)
ROWS = [
    Row("cursor", "cursor_calls", ("cases",), **SCRIPTED | {"exact_numeric": False}, construction_errors=False),
    Row("mad", "mad_cases", ("cases",), **SCRIPTED | {"ordered": mad_order}),
    Row("count_values", "count_values_cases", ("cases",), **SCRIPTED | {"ordered": False},
        construction_errors=False),
    Row("topk", "topk_cases", ("cases",), **SCRIPTED, construction_errors=False),
    Row("quantile_aggregate", "quantile_aggregate_cases", ("cases",), **SCRIPTED, construction_errors=False),
    Row("limit", "limit_cases", ("cases",), arguments=sampler, inputs=("ratio_sampler",),
        **SCRIPTED, construction_errors=False),
    *(Row(f"matrix_reader[{roster}]", "matrix_reader_cases", ("cases",), arguments=lambda _, r=roster: (r,),
          **SCRIPTED) for roster in ("zero", "ordinary", "clipped", "timestamp")),
    *(Row(f"native_matrix[{panel}]", "native_matrix_cases", ("cases",), arguments=lambda _, p=panel: (p,),
          **SCRIPTED, **matrix_panel(panel))
      for panel in ("unvisited-primary", "unvisited-supplement", "unvisited-phases", "native-valid", "native-checked",
                    "native-notes", "matrix-copy", "instant-copy", "native-recovery")),
    Row("temporal_quantile", "temporal_quantile_cases", ("cases",), **SCRIPTED),
    Row("temporary_quantile", "temporary_quantile_cases", ("cases",), **SCRIPTED),
    Row("scheduled_selector", "scheduled_selector_cases", ("cases",), **SCRIPTED | {"ordered": scheduled_order}),
    Row("logical_bucket", "logical_bucket_cases", ("cases",), **SCRIPTED, construction_errors=False),
    Row("output_label", "output_label_cases", ("cases",), **SCRIPTED, construction_errors=False),
    Row("scalar_trim", "scalar_trim_cases", ("cases",), **SCRIPTED),
    Row("info", "info_cases", ("cases",), **SCRIPTED | {"ordered": False, "exact_numeric": False},
        validator=checked_answers("info_cases")),
    Row("histogram_call", "histogram_call_cases", ("cases", "provider_fault_cases"),
        **SCRIPTED | {"exact_numeric": False}),
    Row("plural_histogram", "plural_histogram_cases", ("cases",), **SCRIPTED | {"ordered": False}),
    Row("default_profile", "default_profile_cases", ("cases",), arguments=default_profile,
        inputs=("upstream_evaluation",), **SCRIPTED),
    Row("streaming_identity", "streaming_identity_cases", ("cases",), **SCRIPTED | {"ordered": False}),
    Row("streaming_chain", "streaming_chain_cases", ("cases",), **SCRIPTED,
        validator=checked_answers("streaming_chain_cases")),
    Row("streaming_numeric", "streaming_numeric_cases", ("cases",), **SCRIPTED,
        validator=checked_answers("streaming_numeric_cases")),
    # Producers of the same modules that no script ran.
    Row("count_values-unscripted", "count_values_cases", ("lookup_cases", "borrowed_input_cases")),
    Row("topk-unscripted", "topk_cases", ("grouped_input_cases", "capacity_cases", "capacity_timing_cases")),
    Row("quantile_aggregate-unscripted", "quantile_aggregate_cases", ("grouped_input_cases", "result_label_cases")),
    Row("temporary_quantile-unscripted", "temporary_quantile_cases",
        ("derived_kind_cases", "plain_lookup_cases", "derived_completion_cases")),
    # Two workloads of one generator reuse ids for different cases, so each is a row of its own.
    *(Row(f"count_set[{size}]", "count_set_cases", ("requests",), arguments=lambda _, s=size: (s, 17))
      for size in (8, 32)),
    # Lists no script ran.
    *(Row(module[:-len("_cases")], module, producers) for module, producers in {
        "absence_argument_cases": ("cases",),
        "aligned_merge_cases": ("aligned_merge_cases", "aligned_merge_performance_cases"),
        "atomic_work_cases": ("atomic_work_cases", "atomic_work_performance_cases"),
        "boolean_rate_cases": ("boolean_rate_cases", "boolean_rate_performance_cases"),
        "borrowed_cleanup_hash_cases": ("borrowed_cleanup_hash_cases",),
        "calendar_dispatch_cases": ("calendar_cases", "calendar_performance_cases"),
        "checked_label_view_cases": ("cases",),
        "comparison_map_label_borrow_cases": ("cases",),
        "delayed_group_cases": ("delayed_group_cases", "delayed_group_performance_cases",
                                "initial_delayed_group_cases", "metadata_cases"),
        "delayed_nested_cases": ("delayed_nested_cases", "delayed_nested_performance_cases"),
        "delayed_ratio_cases": ("delayed_ratio_cases", "delayed_ratio_performance_cases"),
        "delayed_raw_pair_cases": ("delayed_raw_pair_cases",),
        "dense_compaction_cases": ("dense_compaction_cases", "dense_compaction_performance_cases"),
        "descriptor_hash_cases": ("descriptor_hash_cases", "descriptor_hash_performance_cases"),
        "direct_rate_family_label_cases": ("cases",),
        "empty_merge_guard_cases": ("empty_merge_guard_cases",),
        "fixed_ranking_cases": ("cases",),
        "float_map_label_borrow_cases": ("cases",),
        "fold_endpoint_key_cases": ("endpoint_cases", "endpoint_key_cases", "endpoint_key_performance_cases"),
        "fold_geometry_cases": ("geometry_cases", "geometry_performance_cases"),
        "fold_group_label_cases": ("fold_group_label_cases",),
        "fold_join_cases": ("cases", "performance_cases"),
        "fold_position_cases": ("functional_cases", "performance_cases"),
        "fold_range_key_cases": ("filter_controls", "numeric_range_cases", "precise_range_cases", "range_key_cases",
                                 "range_key_performance_cases"),
        "frame_cases": ("cases",),
        "frozen_pair_ordinal_cases": ("frozen_pair_ordinal_cases",),
        "generated_label_cases": ("generated_label_cases", "generated_label_functional_cases",
                                  "generated_label_performance_cases"),
        "group_contributor_cases": ("cases", "empty_owner_cases", "identity_cases", "local_join_cases",
                                    "mapped_cases", "output_identity_cases", "performance_cases",
                                    "projected_cases", "single_group_value_cases"),
        "grouped_join_cases": ("cases", "ordered_parent_cases"),
        "histogram_contributor_cases": ("cases",),
        "histogram_streaming_cases": ("cases",),
        "instant_set_cases": ("cases", "performance_cases"),
        "literal_count_extrema_cases": ("literal_count_extrema_cases", "literal_count_extrema_performance_cases"),
        "literal_deriv_cases": ("literal_deriv_C_cases", "literal_deriv_cases", "literal_deriv_performance_cases"),
        "literal_filter_cases": ("literal_filter_cases", "literal_filter_performance_cases",
                                 "literal_filter_supplement_cases"),
        "literal_fold_cases": ("literal_fold_cases", "literal_fold_performance_cases"),
        "literal_predecessor_cases": ("literal_predecessor_C_cases", "literal_predecessor_cases",
                                      "literal_predecessor_performance_cases"),
        "literal_rate_cases": ("literal_rate_cases", "literal_rate_performance_cases"),
        "literal_variance_cases": ("literal_variance_C_cases", "literal_variance_cases",
                                   "literal_variance_performance_cases"),
        "mapped_fold_label_cases": ("cases",),
        "mapped_label_borrow_cases": ("cases",),
        "mapped_rate_cases": ("cases", "performance_cases"),
        "mapped_rate_label_borrow_cases": ("cases",),
        "mapped_reducer_label_cases": ("cases",),
        "native_endpoint_cases": ("native_endpoint_cases", "native_endpoint_performance_cases"),
        "native_final_cases": ("native_final_cases", "native_final_performance_cases"),
        "native_group_map_cases": ("cases",),
        "native_group_owner_cases": ("native_group_cases", "native_group_performance_cases",
                                     "new_performance_cases"),
        "native_second_cases": ("native_second_cases", "native_second_performance_cases"),
        "native_terminal_cases": ("native_terminal_cases", "native_terminal_performance_cases"),
        "observed_filter_cases": ("new_observed_filter_cases", "observed_filter_cases",
                                  "observed_filter_performance_cases"),
        "ordered_label_identity_cases": ("ordered_label_identity_cases",),
        "owned_label_cases": ("binary_result_cases", "cases"),
        "pair_frontier_cases": ("performance_cases",),
        "prepared_root_index_cases": ("prepared_root_index_cases",),
        "range_rate_cases": ("cases", "performance_cases"),
        "rank_completion_cases": ("cases",),
        "rank_prefix_cases": ("cases",),
        "rate_acquisition_cases": ("empty_cases", "instant_cases", "instant_empty_cases", "instant_performance_cases",
                                   "no_reset_cases", "no_reset_performance_cases", "performance_cases"),
        "rate_family_label_borrow_cases": ("cases",),
        "rate_group_label_cases": ("metadata_cases", "rate_group_label_cases"),
        "scalar_arithmetic_cases": ("cases",),
        "scalar_group_cases": ("cases",),
        "scalar_map_label_borrow_cases": ("cases",),
        "scheduled_label_cases": ("cases",),
        "selector_group_label_cases": ("selector_group_label_cases",),
        "selector_prefix_cases": ("cases",),
        "selector_suffix_cases": ("cases",),
        "single_reset_cases": ("single_reset_cases", "single_reset_performance_cases"),
        "unique_group_index_cases": ("unique_group_index_cases",),
        "utf8_work_cases": ("cases",),
        "window_ratio_cases": ("window_ratio_cases",),
        "wrapped_group_cases": ("cases", "performance_cases"),
    }.items()),
    Row("rate_root_label", "rate_root_label_cases", ("cases", "filter_cases", "metadata_cases"), seeded=True),
]
BY_NAME = {row.name: row for row in ROWS}


def known_differences():
    """The recorded failing ids of every row ({row: {class: [ids]}}), checked against the table and the classes.

    The file's "classes" object describes every class the "lists" object uses, and no other: what Prometheus does,
    what the engine does, and a query that shows it where a short one exists.
    """
    document = json.loads(KNOWN.read_text())
    if type(document) is not dict or set(document) != {"classes", "lists"}:
        raise ValueError('known_differences.json: expected the objects "classes" and "lists"')
    described, known = document["classes"], document["lists"]
    for name, entry in described.items():
        if (type(entry) is not dict or set(entry) != {"description", "example"}
                or type(entry["description"]) is not str or not entry["description"].strip()
                or not (entry["example"] is None or type(entry["example"]) is str and entry["example"].strip())):
            raise ValueError(f"known_differences.json: class {name}: expected a description and an example or null")
    used = set()
    for name, classes in known.items():
        if name not in BY_NAME:
            raise ValueError(f"known_differences.json: no row named {name}")
        used |= set(classes)
        ids = [ident for members in classes.values() for ident in members]
        if len(ids) != len(set(ids)):
            raise ValueError(f"known_differences.json: {name}: an id sits under two classes")
    if used != set(described):
        raise ValueError(f"known_differences.json: classes used but not described: {sorted(used - set(described))}; "
                         f"described but not used: {sorted(set(described) - used)}")
    return known


# -- case lists -----------------------------------------------------------------------------------------------------

def _hex_base64(value):
    return base64.b64encode(bytes.fromhex(value)).decode()


def _dataset_from_hex(dataset):
    dataset = deepcopy(dataset)
    for series in dataset["series"]:
        for label in series["labels"]:
            label["name"], label["value"] = _hex_base64(label["name"]), _hex_base64(label["value"])
    return dataset


def _is_request(value):
    return type(value) is dict and "mode" in value and "profile" in value and ("query" in value
                                                                              or "query_bytes" in value)


def adapt(value):
    """The cases of a producer's return value, each as {request, dataset, faults}.

    Producers return lists of cases, lists of {dataset, requests} groups, (dataset, requests, ...) tuples or helper
    packets. Keys other than request, dataset and faults are bookkeeping of the producer and are dropped.
    """
    if isgenerator(value):
        value = list(value)
    if type(value) is tuple:
        if len(value) >= 2 and type(value[0]) is dict and type(value[1]) is list and all(map(_is_request, value[1])):
            return [{"request": request, "dataset": value[0], "faults": {}} for request in value[1]]
        if type(value[0]) is list and value[0] and type(value[0][0]) is dict and value[0][0].get("op") == "dataset":
            return adapt(value[0])
        raise TypeError("unknown tuple shape")
    if type(value) is not list:
        raise TypeError(f"not a case list ({type(value).__name__})")
    out, dataset = [], None
    for item in value:
        if type(item) is not dict:
            raise TypeError("list element is not a dict")
        if "request" in item and "dataset" in item:
            out.append({"request": item["request"], "dataset": item["dataset"], "faults": item.get("faults") or {}})
        elif "requests" in item and "dataset" in item:
            out.extend({"request": request, "dataset": item["dataset"], "faults": {}} for request in item["requests"])
        elif item.get("op") == "dataset":
            dataset = _dataset_from_hex(item["dataset"])
        elif "expression" in item and "dataset_id" in item:
            if dataset is None:
                raise TypeError("request packet before its dataset packet")
            request = {key: entry for key, entry in item.items() if key not in ("dataset_id", "expression")}
            request["query_bytes"] = _hex_base64(item["expression"])
            out.append({"request": request, "dataset": dataset, "faults": {}})
        else:
            raise TypeError("unknown list element keys: " + ",".join(sorted(map(str, item))))
    return out


def _plain(value):
    return json.loads(json.dumps(value))


def cases(row, inputs):
    """The row's cases in producer order, as plain JSON values.

    An id may repeat only for an identical case, which is kept once. Cases that share a dataset object keep
    sharing one copy, so the replay sends that dataset once.
    """
    module = import_module(row.module)
    out, seen, datasets, seed = [], {}, {}, None
    for producer in row.producers:
        # The producers read their seed and copy what they change, so one list serves them all.
        extra = {"seed": seed} if seed is not None else {}
        produced = getattr(module, producer)(*row.arguments(inputs), **extra)
        if row.seeded and seed is None:
            seed = produced
        for case in adapt(produced):
            if id(case["dataset"]) not in datasets:
                text = json.dumps(case["dataset"], sort_keys=True)
                # The producer's object stays referenced, so its id is not reused while this runs.
                datasets[id(case["dataset"])] = (case["dataset"], json.loads(text), hashlib.sha256(text.encode()))
            _, dataset, digest = datasets[id(case["dataset"])]
            request, faults = _plain(case["request"]), _plain(case["faults"])
            identity = (digest.hexdigest(), json.dumps(request, sort_keys=True), json.dumps(faults, sort_keys=True))
            ident = request["id"]
            if ident in seen:
                if seen[ident] != identity:
                    raise ValueError(f"{row.name}: id {ident} names two different cases")
                continue
            seen[ident] = identity
            out.append({"request": request, "dataset": dataset, "faults": faults})
    if not out:
        raise ValueError(f"{row.name}: no cases")
    return out


# -- capture and replay ---------------------------------------------------------------------------------------------

def capture(row, upstream, oracle, inputs, output=None):
    started = time.monotonic()
    rows = cases(row, inputs | {"upstream": str(directory(upstream))})
    reference = cursor_calls.capture(upstream, oracle, rows, subject="case-list",
                                     construction_errors=row.construction_errors, result_validator=row.validator,
                                     parent=output)
    return {"list": row.name, "capture": str(reference), "cases": len(rows),
            "seconds": round(time.monotonic() - started, 1)}


def order(row, request):
    value = row.ordered(request) if callable(row.ordered) else row.ordered
    if type(value) is not bool:
        # A truthy non-boolean would turn an undecided order contract into a strict one without anyone saying so.
        raise ValueError(f"{row.name}: the ordering contract must be boolean, not {value!r}")
    return value or request["mode"] == "range"


def helper_packets(rows, page_size, encoded=None):
    """Helper input: each distinct dataset with its faults once, followed by the requests that use it.

    `encoded` keeps each dataset's helper encoding by object id, for callers that send the same rows again.
    """
    groups, packets, encoded = {}, {}, {} if encoded is None else encoded
    for case in rows:
        key = (id(case["dataset"]), json.dumps(case["faults"], sort_keys=True))
        if key not in groups:
            ident = f"dataset-{len(groups)}"
            groups[key] = {"id": ident, "requests": []}
            if key[0] not in encoded:
                encoded[key[0]] = dataset_hex(case["dataset"])
            packets[key] = [{"op": "dataset", "dataset_id": ident, "page_size": page_size,
                             "dataset": encoded[key[0]], "faults": deepcopy(case["faults"])}]
        groups[key]["requests"].append(case["request"])
        packets[key].append(request_hex(case["request"], groups[key]["id"]))
    return list(groups.values()), [packet for key in groups for packet in packets[key]]


def run_helper(binary, rows, page_size, task, encoded=None):
    groups, packets = helper_packets(rows, page_size, encoded)
    (task / "requests.jsonl").write_text("".join(json.dumps(packet) + "\n" for packet in packets))
    with ((task / "requests.jsonl").open("rb") as stdin, (task / "candidate.jsonl").open("wb") as stdout,
          (task / "candidate.stderr").open("wb") as stderr):
        done = subprocess.run([str(binary)], stdin=stdin, stdout=stdout, stderr=stderr, timeout=1800, check=False)
    if done.returncode:
        raise RuntimeError(f"the query helper exited {done.returncode}; evidence: {task}")
    responses = [json.loads(line) for line in (task / "candidate.jsonl").read_text().splitlines()]
    by_id = {outcome["id"]: outcome for outcome in checked_candidate_ids(responses, groups, "case list")}
    return [by_id[case["request"]["id"]] for case in rows]


def numeric_contracts(rows, answers, oracle, task):
    """Whether each expression has an exact numeric contract, from the oracle's own analysis.

    An expression the oracle cannot parse must have a request or construction error as its captured answer: then
    there are no numbers to compare. Anything else in the analysis that does not fit the capture is an error.
    """
    path = task / "analyze-requests.json"
    path.write_text(json.dumps([case["request"] for case in rows]) + "\n")
    done = subprocess.run([str(oracle), "--analyze", str(path)], capture_output=True, timeout=600, check=False)
    if done.returncode:
        raise RuntimeError(f"oracle analysis failed: {done.stderr.decode(errors='replace')[-400:]}")
    document = json.loads(done.stdout)
    if any(document.get(key) != value for key, value in cursor_calls.PROFILE.items()):
        raise ValueError("the oracle's analysis comes from another reference profile than the capture")
    analyses = document["analyses"]
    if [row["id"] for row in analyses] != [case["request"]["id"] for case in rows]:
        raise ValueError("the oracle's analysis roster differs from the case list")
    exact = {}
    for row in analyses:
        answer = answers[row["id"]]
        if row.get("error") is not None:
            if answer["kind"] != "error" or answer["error"]["phase"] not in ("request", "construction"):
                raise ValueError(f"{row['id']}: the oracle cannot parse an expression it answered")
            exact[row["id"]] = False
        elif type(row.get("exact_numeric")) is not bool:
            raise ValueError(f"{row['id']}: the oracle's analysis has no numeric contract")
        else:
            exact[row["id"]] = row["exact_numeric"]
    return exact


class Judge:
    """Compares helper answers with Prometheus answers under one row's rule."""

    def __init__(self, row, rows, answers, oracle, task):
        self.row = row
        self.by_id = {case["request"]["id"]: case for case in rows}
        self.position = {ident: index for index, ident in enumerate(self.by_id)}
        self.exact = (numeric_contracts(rows, answers, oracle, task) if row.exact_numeric == "analyze"
                      else dict.fromkeys(self.by_id, row.exact_numeric))

    def failing(self, answers, outcomes):
        """Failing ids among the ids of `answers` ({id: Prometheus answer}), with the comparison report.

        `outcomes` holds the helper's answers by id.
        """
        ids = sorted(answers, key=self.position.__getitem__)
        cases = [self.by_id[ident] for ident in ids]
        expected = {"schema_version": 1, "results": [answers[ident] for ident in ids]}
        candidate = [outcomes[ident] for ident in ids]
        if self.row.comparator is not None:
            report = self.row.comparator(cases, expected, candidate)
        else:
            entries = [{"request": case["request"], "result": answers[ident],
                        "source_command": {"ordered": order(self.row, case["request"])},
                        "exact_numeric": self.exact[ident]} for ident, case in zip(ids, cases)]
            # Stored answers were checked when the capture was loaded, asked-again ones when they arrived.
            report, _ = qualify_outputs(entries, candidate, reference_checked=True)
        failing = set(report["semantic_failures"]) | set(report["open"])
        if self.row.strict_bits:
            failing |= {difference["id"] for difference in report["bitwise_differences"]}
        return failing, report


class Recheck:
    """Asks Prometheus again about differing cases and keeps every distinct answer it gives, for one process.

    `ask(ids)` returns {id: answer} from one more run of the oracle. A case is varying when the helper's answer
    passes against one of Prometheus's answers and fails against another; the replay leaves it out of the verdict.
    The answers are kept across the page sizes of one process; each page's helper answers are judged anew.
    """

    def __init__(self, stored, ask, check=checked_results):
        self.stored, self.ask, self.check = stored, ask, check
        self.answers, self.asked = {}, Counter()

    def known(self, ident):
        if ident not in self.answers:
            stored = self.stored[ident]
            self.answers[ident] = {json.dumps(stored, sort_keys=True): stored}
        return list(self.answers[ident].values())

    def varying(self, ids, judge, outcomes):
        """Ids among `ids` that pass against one answer seen and fail against another, under the judge's rule.

        A decided id is not asked again; an id whose verdict never changes costs RECHECKS asks in this process.
        """
        verdicts, judged = {ident: set() for ident in ids}, Counter()
        while True:
            undecided = [ident for ident in ids if len(verdicts[ident]) < 2]
            for index in range(max((len(self.known(ident)) for ident in undecided), default=0)):
                batch = {ident: self.known(ident)[index] for ident in undecided
                         if judged[ident] <= index < len(self.known(ident))}
                if batch:
                    failing, _ = judge.failing(batch, outcomes)
                    for ident in batch:
                        verdicts[ident].add(ident in failing)
                        judged[ident] = index + 1
            undecided = [ident for ident in ids if len(verdicts[ident]) < 2 and self.asked[ident] < RECHECKS]
            if not undecided:
                return {ident for ident in ids if len(verdicts[ident]) == 2}
            reply = self.ask(undecided)
            if set(reply) != set(undecided):
                # Without this an id the oracle leaves out would be asked for ever.
                raise ValueError(f"the oracle did not answer every case it was asked again: "
                                 f"{sorted(set(undecided) ^ set(reply))[:10]}")
            for ident, answer in reply.items():
                self.check({"schema_version": 1, "results": [answer]})
                self.asked[ident] += 1
                self.answers[ident].setdefault(json.dumps(answer, sort_keys=True), answer)


def decide(row, judge, recheck, stored, outcomes, recorded):
    """One replay's verdict: failing ids, the report, new failures, recorded cases now passing, varying cases."""
    failing, report = judge.failing(stored, outcomes)
    varies = set(recorded.get("R", ()))
    listed = {ident for members in recorded.values() for ident in members}
    if not listed <= set(stored):
        raise ValueError(f"{row.name}: known_differences.json names ids the list does not have: "
                         f"{sorted(listed - set(stored))[:10]}")
    expected_failing = listed - varies
    new, fixed = (failing - varies) - expected_failing, expected_failing - (failing - varies)
    varying = recheck.varying(sorted(new | fixed), judge, outcomes) if new or fixed else set()
    return failing, report, new - varying, fixed - varying, varying


def shared_datasets(rows):
    """Let cases with equal datasets share one object, so the helper receives each dataset once."""
    shared = {}
    for case in rows:
        key = hashlib.sha256(json.dumps(case["dataset"], sort_keys=True).encode()).digest()
        case["dataset"] = shared.setdefault(key, case["dataset"])
    return rows


def oracle_asker(oracle, rows, task):
    by_id = {case["request"]["id"]: case for case in rows}
    oracle = Path(oracle)
    made_by = cursor_calls.sha(oracle)

    def ask(ids):
        # The oracle is shared with other runs, which rebuild it when its sources change.
        if cursor_calls.sha(oracle) != made_by:
            raise RuntimeError("the oracle changed while this replay was running; run it again")
        path = task / "recheck-inputs.json"
        path.write_text(json.dumps([by_id[ident] for ident in ids]) + "\n")
        done = subprocess.run([str(oracle), "--cases", str(path)], capture_output=True, timeout=1800, check=False)
        if done.returncode:
            raise RuntimeError(f"asking the oracle again failed: {done.stderr.decode(errors='replace')[-400:]}")
        return {item["result"]["id"]: item["result"] for item in json.loads(done.stdout)["cases"]}

    return ask


def rerun_hint(name, page_size):
    return (f"Run it again keeping the evidence: python3 -m pytest tests/promql-conformance/test_conformance.py "
            f"-k 'test_case_list[page{page_size}-{name}]' --promql-pages {page_size} --promql-keep")


def replay(row, reference, binary, oracle, page_sizes, output=None, keep=False):
    """Replay one capture at each page size, from one loaded reference; one summary per page size."""
    started = time.monotonic()
    reference = directory(reference)
    binary = Path(binary).resolve(strict=True)
    task = directory(tempfile.mkdtemp(prefix="case-list-replay-", dir=directory(output or scratch_root())))
    # The capture binds the cases to Prometheus's answers; regenerating the list here would only repeat that work.
    rows = json.loads((reference / "inputs.json").read_bytes())
    rows, expected = cursor_calls.load_reference(reference, rows, construction_errors=row.construction_errors,
                                                 result_validator=row.validator, oracle=oracle)
    rows = shared_datasets(rows)
    stored = {result["id"]: result for result in expected["results"]}
    judge = Judge(row, rows, stored, oracle, task)
    # A row's own comparator checks the answers it is given; the others rely on the check made on arrival.
    recheck = Recheck(stored, oracle_asker(oracle, rows, task),
                      (lambda document: None) if row.comparator else checked_results)
    recorded = known_differences().get(row.name, {})
    classes = {ident: name for name, members in recorded.items() for ident in members}
    summaries, setup, encoded = [], round(time.monotonic() - started, 1), {}
    for page_size in page_sizes:
        began = time.monotonic()
        page = task / f"page{page_size}"
        page.mkdir()
        try:
            outcomes = run_helper(binary, rows, page_size, page, encoded)
        except RuntimeError as error:
            raise RuntimeError(f"{error}. A pytest run removes this evidence when it ends; "
                               f"{rerun_hint(row.name, page_size)}") from None
        outcomes = {outcome["id"]: outcome for outcome in outcomes}
        asked = sum(recheck.asked.values())
        failing, report, new, fixed, varying = decide(row, judge, recheck, stored, outcomes, recorded)
        summary = {"list": row.name, "page_size": page_size, "cases": len(rows), "failing": len(failing),
                   "recorded": len(set(classes) - set(recorded.get("R", ()))), "new_failures": sorted(new),
                   "now_passing": {ident: classes[ident] for ident in sorted(fixed)},
                   "varying": sorted(varying), "oracle_asks": sum(recheck.asked.values()) - asked,
                   "unsupported_reasons": Counter(base64.b64decode(reason).decode("utf-8", "backslashreplace")
                                                  for reason in report["open"].values()),
                   "seconds": round(time.monotonic() - began, 1), "setup_seconds": setup, "evidence": str(page)}
        if new or fixed:
            summary["message"] = (
                f"{row.name} at page size {page_size}: {len(new)} cases fail that known_differences.json does not "
                f"list: {sorted(new)}; {len(fixed)} listed cases now pass: {summary['now_passing']}. "
                f"{rerun_hint(row.name, page_size)}")
        (page / "report.json").write_text(json.dumps(summary | {"failing_ids": sorted(failing),
                                                                "semantic_failures": report["semantic_failures"],
                                                                "open": report["open"],
                                                                "bitwise_differences": report["bitwise_differences"]},
                                                     indent=1) + "\n")
        if not (new or fixed or varying or keep):
            # The helper's input and output of a clean replay are large and tell nothing more than report.json.
            for name in ("requests.jsonl", "candidate.jsonl"):
                (page / name).unlink(missing_ok=True)
        summaries.append(summary)
    return summaries


def parse_inputs(values):
    out = {}
    for value in values:
        name, _, path = value.partition("=")
        if not name or not path:
            raise SystemExit(f"--input expects NAME=DIR, got {value!r}")
        out[name] = str(directory(path))
    return out


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    action = parser.add_mutually_exclusive_group(required=True)
    action.add_argument("--list", action="store_true", help="print the row names")
    action.add_argument("--capture", metavar="NAME")
    action.add_argument("--replay", metavar="NAME")
    parser.add_argument("--upstream", help="the pinned Prometheus sources (capture)")
    parser.add_argument("--reference", help="a capture of the same row (replay)")
    parser.add_argument("--binary", help="the query helper program (replay)")
    parser.add_argument("--oracle", help="the oracle built by build.py: it answers the cases (capture) and analyses "
                        "expressions and answers re-checks (replay); a replay needs the oracle of its capture")
    parser.add_argument("--page-size", default="1024", help="one page size, or several separated by commas (replay)")
    parser.add_argument("--input", action="append", default=[], help="NAME=DIR: another capture a row needs")
    parser.add_argument("--output", help="directory for the capture or the replay evidence (default: the scratch root)")
    parser.add_argument("--keep", action="store_true", help="keep the helper's input and output of a passing replay")
    args = parser.parse_args()
    if args.list:
        print("\n".join(row.name for row in ROWS))
        return 0
    name = args.capture or args.replay
    if name not in BY_NAME:
        parser.error(f"no row named {name}; see --list")
    row, inputs = BY_NAME[name], parse_inputs(args.input)
    if args.capture:
        missing = set(row.inputs) - set(inputs)
        if missing:
            parser.error(f"{name} needs --input for: {', '.join(sorted(missing))}")
        if not (args.upstream and args.oracle):
            parser.error("--capture needs --upstream and --oracle")
        print(json.dumps(capture(row, args.upstream, args.oracle, inputs, args.output)), flush=True)
        return 0
    if not (args.reference and args.binary and args.oracle):
        parser.error("--replay needs --reference, --binary and --oracle")
    try:
        page_sizes = [int(size) for size in args.page_size.split(",")]
    except ValueError:
        parser.error("--page-size expects integers separated by commas")
    if not page_sizes or min(page_sizes) < 1 or len(set(page_sizes)) != len(page_sizes):
        parser.error("--page-size expects distinct positive integers")
    summaries = replay(row, args.reference, args.binary, args.oracle, page_sizes, args.output, args.keep)
    for summary in summaries:
        print(json.dumps(summary), flush=True)
    for summary in summaries:
        if "message" in summary:
            print(summary["message"], flush=True)
    return int(any("message" in summary for summary in summaries))


if __name__ == "__main__":
    raise SystemExit(main())
