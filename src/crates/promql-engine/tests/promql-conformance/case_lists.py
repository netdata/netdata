"""One table of query case lists: capture Prometheus's answers, replay them against the query helper.

Each row names a case list (a module, its producer functions and their arguments) and how its answers are compared.
A capture asks the oracle's `--cases` mode (`case_capture.capture`) for every case of a row. A replay gives the
cases the capture holds to the query helper at one page size and compares the answers; the producers run only at
capture time. The replay passes when its failing ids equal the ids recorded for the row in `known_differences.json`,
apart from class R (cases whose verdict changes with Prometheus's answer from run to run, left out of the verdict).
The "classes" object of that file describes every class of difference it records. The test driver
(`test_conformance.py`) calls `capture` and `replay` in its own process.

A failing id is a case whose answer differs, a case the helper answers "unsupported", a case on which the helper
program stops, and, for a row with `strict_bits`, a case with a paired binary64 difference.

Each replay also compares the engine's sample statistics with Prometheus's for the cases whose answer is a success
that passes (statistics_verdict): the total queryable samples and the samples read must be equal, apart from the ids
recorded in the "statistics" object of `known_differences.json`; the peak samples are only counted. A list compares
at least one case, unless its row gives the reason why it compares none (`statistics_exempt`).
"""
import base64
import hashlib
import json
import re
import subprocess
import tempfile
import time
from collections import Counter
from dataclasses import dataclass, field
from copy import deepcopy
from importlib import import_module
from inspect import isgenerator
from pathlib import Path
from typing import Callable

import case_capture
from build import directory
from compare import JUDGED, checked_results, engine_statistics, statistics_apart
from difference import covers, described, request_text
import layout
from query import checked_candidate_ids, dataset_hex, qualify_outputs, request_hex

KNOWN = layout.ROOT / "known_differences.json"
STATISTICS = case_capture.STATISTICS
# How often, at most, a differing id is asked again before it counts as a real change (see recheck).
RECHECKS = 24
# How many cases of a list may stop the helper program at one page size; more mean that the helper itself is broken.
STOPS = 100
# How difference.described begins when the engine gave no answer that can be compared.
NO_ANSWER = ("stopped: ", "malformed result")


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
    # Why the list compares the sample statistics of no case; empty when it compares some. A list that compares none
    # without a reason fails, and so does a list with a reason that compares some (see statistics_verdict).
    statistics_exempt: str = ""
    # The only page sizes the list runs at, of those the run asks for; empty for all. For a list whose cases are many
    # and not made around page borders.
    page_sizes: tuple = ()
    # The cases the list compares (at every page size); None only where the count varies. A changed count fails.
    cases: int = field(kw_only=True)


def matrix_panel(panel):
    import native_matrix_checks

    validators = {}

    def validator(document):
        # Building a panel's validator produces its cases; every case_lists.py process would pay for all nine.
        if panel not in validators:
            validators[panel] = native_matrix_checks.result_validator(panel)
        return validators[panel](document)

    return dict(validator=validator,
                comparator=lambda cases, expected, outcomes: native_matrix_checks.qualify_outcomes(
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
    # Prometheus assembles these results from a Go map, so their row order changes from run to run.
    unordered = ("scheduled:projection:", "scheduled:window-merge:", "scheduled:written-name:",
                 "scheduled:written-type:")
    return not request["id"].startswith(unordered) or not request["id"].endswith(":fold")


def plural_order(request):
    # Prometheus defines the instant row order of sort_by_label; the other queries compare it only in range mode.
    return request["query"].startswith("sort_by_label")


def sorted_root(request):
    # Sorting functions, topk and bottomk define the row order of an instant result. Among equal values the order is
    # that of their input, and the functions of classic histograms take theirs from a Go map.
    query = request["query"]
    return query.startswith(("sort", "topk", "bottomk")) and "histogram_quantile" not in query and (
        "histogram_fraction" not in query)


# Lists that a dedicated script ran before this table keep its strictness: exact numbers, paired bits and row order.
# Prometheus builds an instant result in a fixed order (groups by their first series present, topk and bottomk by
# value), so these rows compare it. Rows that set ordered=False compare row order only where upstream's tests do.
SCRIPTED = dict(ordered=True, exact_numeric=True, strict_bits=True)
ROWS = [
    Row("cursor", "case_capture", ("cases",), **SCRIPTED | {"exact_numeric": False}, construction_errors=False,
        cases=82),
    Row("mad", "mad_cases", ("cases",), **SCRIPTED | {"ordered": mad_order}, cases=2248),
    Row("count_values", "count_values_cases", ("cases",), **SCRIPTED | {"ordered": False},
        construction_errors=False, cases=796),
    Row("topk", "topk_cases", ("cases",), **SCRIPTED, construction_errors=False, cases=4078),
    Row("quantile_aggregate", "quantile_aggregate_cases", ("cases",), **SCRIPTED, construction_errors=False,
        cases=3773),
    Row("limit", "limit_cases", ("cases",), arguments=sampler, inputs=("ratio_sampler",),
        **SCRIPTED, construction_errors=False, cases=2641),
    *(Row(f"matrix_reader[{roster}]", "matrix_reader_cases", ("cases",), arguments=lambda _, r=roster: (r,),
          **SCRIPTED, cases=cases)
      for roster, cases in {"zero": 220, "ordinary": 1832, "clipped": 370, "timestamp": 376}.items()),
    *(Row(f"native_matrix[{panel}]", "native_matrix_cases", ("cases",), arguments=lambda _, p=panel: (p,),
          **SCRIPTED, **matrix_panel(panel), cases=cases)
      for panel, cases in {"unvisited-primary": 1512, "unvisited-supplement": 1259, "unvisited-phases": 336,
                           "native-valid": 24, "native-checked": 123, "native-notes": 17, "matrix-copy": 39,
                           "instant-copy": 8, "native-recovery": 126}.items()),
    Row("temporal_quantile", "temporal_quantile_cases", ("cases",), **SCRIPTED, cases=2168),
    Row("temporary_quantile", "temporary_quantile_cases", ("cases",), **SCRIPTED, cases=84),
    Row("scheduled_selector", "scheduled_selector_cases", ("cases",), **SCRIPTED | {"ordered": scheduled_order},
        cases=560),
    Row("logical_bucket", "logical_bucket_cases", ("cases",), **SCRIPTED, construction_errors=False,
        statistics_exempt="every case is an error answer (histograms with malformed spans), and an error "
                          "answer is not compared", cases=96),
    Row("output_label", "output_label_cases",
        ("cases",
         "late_cleanup_cases", "equal_label_set_cases", "mixed_name_cases", "empty_name_cases", "first_error_cases"),
        **SCRIPTED, construction_errors=False, cases=954),
    Row("parse_error", "parse_error_cases", ("parse_error_cases",), **SCRIPTED,
        statistics_exempt="every case is a parse error, which has no statistics", cases=100),
    Row("scalar_trim", "scalar_trim_cases", ("cases", "rejected_element_cases", "fault_cases"), **SCRIPTED,
        cases=100),
    Row("info", "info_cases", ("cases", "fixed_window_cases"), **SCRIPTED | {"ordered": False, "exact_numeric": False},
        validator=checked_answers("info_cases"), cases=255),
    Row("histogram_call", "histogram_call_cases", ("cases", "provider_fault_cases", "fixed_window_cases",
                                                   "fixed_annotation_cases"),
        **SCRIPTED | {"exact_numeric": False}, cases=254),
    Row("plural_histogram", "plural_histogram_cases", ("cases",), **SCRIPTED | {"ordered": plural_order}, cases=516),
    Row("default_profile", "default_profile_cases", ("cases",), arguments=default_profile,
        inputs=("upstream_evaluation",), **SCRIPTED, cases=42),
    Row("subquery_matrix", "subquery_matrix_cases", 
        ("empty_grid_cases", "fixed_grid_cases", "order_cases", "nested_group_cases"), **SCRIPTED, cases=4053),
    Row("streaming_identity", "streaming_identity_cases", ("cases",), **SCRIPTED | {"ordered": False}, cases=124),
    Row("streaming_chain", "streaming_chain_cases", ("cases",), **SCRIPTED,
        validator=checked_answers("streaming_chain_cases"), cases=96),
    Row("streaming_numeric", "streaming_numeric_cases", ("cases",), **SCRIPTED,
        validator=checked_answers("streaming_numeric_cases"), cases=96),
    # Producers of the same modules that no script ran.
    Row("count_values-unscripted", "count_values_cases", ("lookup_cases", "borrowed_input_cases"), cases=624),
    Row("topk-unscripted", "topk_cases", ("grouped_input_cases", "capacity_cases", "capacity_timing_cases"),
        cases=7183),
    Row("quantile_aggregate-unscripted", "quantile_aggregate_cases", ("grouped_input_cases", "result_label_cases"),
        cases=1920),
    Row("temporary_quantile-unscripted", "temporary_quantile_cases",
        ("derived_kind_cases", "plain_lookup_cases", "derived_completion_cases"), cases=4046),
    # Two workloads of one generator reuse ids for different cases, so each is a row of its own.
    *(Row(f"count_set[{size}]", "count_set_cases", ("requests",), arguments=lambda _, s=size: (s, 17), cases=cases)
      for size, cases in {8: 5, 32: 5}.items()),
    # Lists no script ran.
    *(Row(module[:-len("_cases")], module, producers, cases=cases) for module, (producers, cases) in {
        "absence_argument_cases": (("cases",), 236),
        "aligned_merge_cases": (("aligned_merge_cases", "aligned_merge_performance_cases"), 332),
        "atomic_work_cases": (("atomic_work_cases", "atomic_work_performance_cases"), 74),
        "boolean_rate_cases": (("boolean_rate_cases", "boolean_rate_performance_cases"), 624),
        "borrowed_cleanup_hash_cases": (("borrowed_cleanup_hash_cases",), 112),
        "calendar_dispatch_cases": (("calendar_cases", "calendar_performance_cases", "fixed_timestamp_cases"), 110),
        "checked_label_view_cases": (("cases",), 552),
        "comparison_map_label_borrow_cases": (("cases",), 1390),
        "delayed_group_cases": (("delayed_group_cases", "delayed_group_performance_cases",
                                "initial_delayed_group_cases", "metadata_cases"), 436),
        "delayed_nested_cases": (("delayed_nested_cases", "delayed_nested_performance_cases"), 360),
        "delayed_ratio_cases": (("delayed_ratio_cases", "delayed_ratio_performance_cases"), 280),
        "delayed_raw_pair_cases": (("delayed_raw_pair_cases",), 208),
        "dense_compaction_cases": (("dense_compaction_cases", "dense_compaction_performance_cases"), 332),
        "descriptor_hash_cases": (("descriptor_hash_cases", "descriptor_hash_performance_cases"), 192),
        "direct_rate_family_label_cases": (("cases",), 3870),
        "empty_label_cases": (("empty_label_cases",), 196),
        "empty_merge_guard_cases": (("empty_merge_guard_cases",), 80),
        "fixed_ranking_cases": (("cases",), 464),
        "float_map_label_borrow_cases": (("cases",), 904),
        "fold_endpoint_key_cases": (("endpoint_cases", "endpoint_key_cases", "endpoint_key_performance_cases"), 1069),
        "fold_geometry_cases": (("aggregated_extended_cases", "geometry_cases", "geometry_performance_cases",
                                "aggregated_extended_at_cases", "fixed_prediction_cases", "reset_hint_cases",
                                "selected_reset_hint_cases", "mixed_schema_cases", "subquery_matrix_cases",
                                "subquery_copy_cases", "subquery_annotation_cases", "rejected_modifier_cases",
                                "smoothing_failure_cases", "anchored_statistics_cases",
                                "smoothed_selector_cases"), 1555),
        "fold_group_label_cases": (("fold_group_label_cases",), 584),
        "fold_join_cases": (("cases", "performance_cases"), 2266),
        "fold_position_cases": (("functional_cases", "performance_cases"), 160),
        "fold_range_key_cases": (("filter_controls", "numeric_range_cases", "precise_range_cases", "range_key_cases",
                                 "range_key_performance_cases"), 973),
        "frame_cases": (("cases",), 30),
        "frozen_pair_ordinal_cases": (("frozen_pair_ordinal_cases",), 24),
        "generated_label_cases": (("generated_label_cases", "generated_label_functional_cases",
                                  "generated_label_performance_cases"), 320),
        "group_contributor_cases": (("cases", "empty_owner_cases", "identity_cases", "local_join_cases",
                                    "mapped_cases", "output_identity_cases", "performance_cases",
                                    "projected_cases", "single_group_value_cases"), 12572),
        "grouped_join_cases": (("cases", "ordered_parent_cases", "invariant_operand_cases"), 2088),
        "histogram_contributor_cases": (("cases",), 436),
        "histogram_streaming_cases": (("cases",), 724),
        "instant_set_cases": (("cases", "performance_cases"), 97),
        "literal_count_extrema_cases": (("literal_count_extrema_cases", "literal_count_extrema_performance_cases"),
                                        1400),
        "literal_deriv_cases": (("literal_deriv_C_cases", "literal_deriv_cases", "literal_deriv_performance_cases"),
                                1248),
        "literal_filter_cases": (("literal_filter_cases", "literal_filter_performance_cases",
                                 "literal_filter_supplement_cases"), 1116),
        "literal_fold_cases": (("literal_fold_cases", "literal_fold_performance_cases"), 932),
        "literal_predecessor_cases": (("literal_predecessor_C_cases", "literal_predecessor_cases",
                                      "literal_predecessor_performance_cases"), 1682),
        "literal_rate_cases": (("literal_rate_cases", "literal_rate_performance_cases"), 844),
        "literal_variance_cases": (("literal_variance_C_cases", "literal_variance_cases",
                                   "literal_variance_performance_cases"), 1098),
        "mapped_fold_label_cases": (("cases",), 4618),
        "mapped_label_borrow_cases": (("cases",), 624),
        "mapped_rate_cases": (("cases", "performance_cases", "fixed_window_cases"), 184),
        "mapped_rate_label_borrow_cases": (("cases",), 1698),
        "mapped_reducer_label_cases": (("cases",), 11410),
        "native_endpoint_cases": (("native_endpoint_cases", "native_endpoint_performance_cases"), 66),
        "native_final_cases": (("native_final_cases", "native_final_performance_cases"), 200),
        "native_group_map_cases": (("cases",), 672),
        "native_group_owner_cases": (("native_group_cases", "native_group_performance_cases",
                                     "new_performance_cases"), 524),
        "native_second_cases": (("native_second_cases", "native_second_performance_cases"), 288),
        "native_terminal_cases": (("native_terminal_cases", "native_terminal_performance_cases"), 244),
        "observed_filter_cases": (("new_observed_filter_cases", "observed_filter_cases",
                                  "observed_filter_performance_cases"), 1120),
        "ordered_label_identity_cases": (("ordered_label_identity_cases",), 64),
        "owned_label_cases": (("binary_result_cases", "cases"), 1816),
        "pair_frontier_cases": (("performance_cases",), 30),
        "prepared_root_index_cases": (("prepared_root_index_cases",), 232),
        "range_rate_cases": (("cases", "performance_cases"), 745),
        "rank_completion_cases": (("cases",), 540),
        "rank_prefix_cases": (("cases",), 540),
        "rate_acquisition_cases": (("empty_cases", "instant_cases", "instant_empty_cases", "instant_performance_cases",
                                   "no_reset_cases", "no_reset_performance_cases", "performance_cases"), 883),
        "rate_family_label_borrow_cases": (("cases",), 2406),
        "rate_group_label_cases": (("metadata_cases", "rate_group_label_cases"), 704),
        "scalar_arithmetic_cases": (("cases",), 2178),
        "scalar_group_cases": (("cases",), 810),
        "scalar_map_label_borrow_cases": (("cases",), 1086),
        "scheduled_label_cases": (("cases",), 104),
        "selector_group_label_cases": (("selector_group_label_cases",), 328),
        "selector_prefix_cases": (("cases",), 104),
        "selector_suffix_cases": (("cases",), 200),
        "single_reset_cases": (("single_reset_cases", "single_reset_performance_cases"), 408),
        "unique_group_index_cases": (("unique_group_index_cases",), 168),
        "utf8_work_cases": (("cases",), 78),
        "window_ratio_cases": (("window_ratio_cases",), 48),
        "wrapped_group_cases": (("cases", "performance_cases"), 1404),
    }.items()),
    # A fixed sample of 4,087 of the 4,074,560 scalar-argument requests (STRIDE in the module).
    Row("scalar_arguments", "netdata_scalar_arguments", ("cases",), strict_bits=True, cases=4087),
    Row("generated", "generated_cases", ("cases",), ordered=sorted_root, page_sizes=(17,), cases=20000),
    Row("generated_findings", "generated_findings_cases", ("cases",), **SCRIPTED, cases=78),
    Row("rate_root_label", "rate_root_label_cases", ("cases", "filter_cases", "metadata_cases"), seeded=True,
        cases=5854),
]
BY_NAME = {row.name: row for row in ROWS}


def _checked_record(where, described, known, fields):
    """Check one record of known_differences.json: classes with `fields`, and lists of ids by row and class.

    A class may also say how its cases differ, with the regular expressions "difference" and
    "request" of difference.covers.
    """
    if type(described) is not dict or type(known) is not dict:
        raise ValueError(f"known_differences.json: {where}expected the objects \"classes\" and \"lists\"")
    for name, entry in described.items():
        if (type(entry) is not dict or set(entry) - {"difference", "request"} != fields
                or type(entry["description"]) is not str or not entry["description"].strip()
                or not (entry["example"] is None or type(entry["example"]) is str and entry["example"].strip())):
            raise ValueError(f"known_differences.json: {where}class {name}: expected {', '.join(sorted(fields))}; "
                             "a description, and an example or null")
        if "request" in entry and "difference" not in entry:
            raise ValueError(f"known_differences.json: {where}class {name}: \"request\" needs \"difference\"")
        for key in entry.keys() & {"difference", "request"}:
            re.compile(entry[key])
    used = set()
    for name, classes in known.items():
        if name not in BY_NAME:
            raise ValueError(f"known_differences.json: {where}no row named {name}")
        used |= set(classes)
        ids = [ident for members in classes.values() for ident in members]
        if len(ids) != len(set(ids)):
            raise ValueError(f"known_differences.json: {where}{name}: an id sits under two classes")
    if used != set(described):
        raise ValueError(f"known_differences.json: {where}classes used but not described: "
                         f"{sorted(used - set(described))}; described but not used: {sorted(set(described) - used)}")
    return known


def _record():
    document = json.loads(KNOWN.read_text())
    if type(document) is not dict or set(document) != {"classes", "lists", "statistics"}:
        raise ValueError('known_differences.json: expected the objects "classes", "lists" and "statistics"')
    if type(document["statistics"]) is not dict or set(document["statistics"]) != {"classes", "lists"}:
        raise ValueError('known_differences.json: statistics: expected the objects "classes" and "lists"')
    return document


def descriptions(statistics=False):
    """The described classes of the record of answers, or of the record of statistics."""
    record = _record()
    return (record["statistics"] if statistics else record)["classes"]


def known_differences():
    """The recorded failing ids of every row ({row: {class: [ids]}}), checked against the table and the classes.

    The file's "classes" object describes every class the "lists" object uses, and no other: what Prometheus does,
    what the engine does, and a query that shows it where a short one exists.
    """
    document = _record()
    return _checked_record("", document["classes"], document["lists"], {"description", "example"})


def statistics_differences():
    """The recorded statistics differences of every row ({row: {class: [ids]}}), checked as known_differences().

    The "statistics" object of the file has its own "classes" and "lists": cases whose answer is equal to
    Prometheus's but one or more JUDGED figures are not. Each class also names those figures.
    """
    record = _record()["statistics"]
    for name, entry in record["classes"].items():
        figures = entry.get("figures") if type(entry) is dict else None
        if type(figures) is not list or not figures or figures != [one for one in JUDGED if one in figures]:
            raise ValueError(f"known_differences.json: statistics: class {name}: the figures must be some of "
                             f"{', '.join(JUDGED)}, in this order")
    return _checked_record("statistics: ", record["classes"], record["lists"], {"figures", "description", "example"})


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

    An id may repeat only for an identical case, which is kept once. Cases with equal datasets share one copy,
    even when the producer made a copy for each case, so the list holds each dataset once.
    """
    module = import_module(row.module)
    out, seen, datasets, copies, seed = [], {}, {}, {}, None
    for producer in row.producers:
        # The producers read their seed and copy what they change, so one list serves them all.
        extra = {"seed": seed} if seed is not None else {}
        produced = getattr(module, producer)(*row.arguments(inputs), **extra)
        if row.seeded and seed is None:
            seed = produced
        for case in adapt(produced):
            if id(case["dataset"]) not in datasets:
                text = json.dumps(case["dataset"], sort_keys=True)
                digest = hashlib.sha256(text.encode())
                if digest.digest() not in copies:
                    copies[digest.digest()] = json.loads(text)
                # The producer's object stays referenced, so its id is not reused while this runs.
                datasets[id(case["dataset"])] = (case["dataset"], copies[digest.digest()], digest)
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

def capture(row, upstream, oracle, inputs, output):
    """Capture one row below `output`; `inputs` maps each name in `row.inputs` to the directory of that capture."""
    started = time.monotonic()
    if set(inputs) != set(row.inputs):
        raise ValueError(f"{row.name} needs the inputs {sorted(row.inputs)}, got {sorted(inputs)}")
    inputs = {name: str(directory(path)) for name, path in inputs.items()}
    rows = cases(row, inputs | {"upstream": str(directory(upstream))})
    reference = case_capture.capture(upstream, oracle, rows, subject="case-list",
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

    The cases are grouped as the oracle's input groups them (case_capture.dataset_groups). `encoded` keeps each
    dataset's helper encoding by object id, for callers that send the same rows again.
    """
    groups, packets, encoded = [], [], {} if encoded is None else encoded
    for number, members in enumerate(case_capture.dataset_groups(rows)):
        ident, first = f"dataset-{number}", rows[members[0]]
        if id(first["dataset"]) not in encoded:
            encoded[id(first["dataset"])] = dataset_hex(first["dataset"])
        requests = [rows[index]["request"] for index in members]
        groups.append({"id": ident, "requests": requests})
        packets.append({"op": "dataset", "dataset_id": ident, "page_size": page_size,
                        "dataset": encoded[id(first["dataset"])], "faults": deepcopy(first["faults"])})
        packets.extend(request_hex(request, ident) for request in requests)
    return groups, packets


def _one_helper(binary, packets, task, suffix):
    """Send `packets` to one helper program; return its answers, its exit status and its error output.

    A helper that a signal ends can leave its last line unfinished; that line is no answer.
    """
    requests, candidate, errors = (task / name for name in (
        f"requests{suffix}.jsonl", f"candidate{suffix}.jsonl", f"candidate{suffix}.stderr"))
    with requests.open("x") as stream:
        for packet in packets:
            stream.write(json.dumps(packet) + "\n")
    with requests.open("rb") as stdin, candidate.open("wb") as stdout, errors.open("wb") as stderr:
        done = subprocess.run([str(binary)], stdin=stdin, stdout=stdout, stderr=stderr, timeout=1800, check=False)
    with candidate.open("rb") as stream:
        answers = [json.loads(line) for line in stream if done.returncode == 0 or line.endswith(b"\n")]
    said = errors.read_text(errors="replace").strip()
    return answers, done.returncode, said or f"exit status {done.returncode}, without a message"


def run_helper(binary, rows, page_size, task, encoded=None):
    """The helper's answers in the order of `rows`.

    The helper program ends when the engine panics or returns an error that is no answer of PromQL. The case it was
    asked then gets the answer {"id", "stopped": what the helper said}, which fails, and a new helper goes on.
    """
    groups, packets = helper_packets(rows, page_size, encoded)
    responses, stops = [], 0
    while len(responses) < len(packets):
        rest, again = packets[len(responses):], []
        if stops and rest[0].get("op") != "dataset":
            # The new helper needs the dataset of the case it goes on with.
            again = [next(packet for packet in reversed(packets[:len(responses)]) if packet.get("op") == "dataset")]
        answers, status, said = _one_helper(binary, again + rest, task, f"-{stops}" if stops else "")
        responses += answers[len(again):]
        failed = (again + rest)[len(answers)] if status and len(answers) < len(again + rest) else None
        if failed is not None and "id" in failed and stops < STOPS:
            stops += 1
            responses.append({"id": failed["id"], "stopped": said})
        elif status or len(responses) != len(packets):
            raise RuntimeError(f"the query helper exited {status} after {len(responses)} of {len(packets)} answers: "
                               f"{said[-400:]}; evidence: {task}")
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
    if any(document.get(key) != value for key, value in case_capture.PROFILE.items()):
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


def decide(row, judge, recheck, stored, outcomes, recorded, described_classes):
    """One replay's verdict: failing ids, the report, new failures, recorded cases now passing, varying cases.

    A recorded case is a new failure as well when its class says how its cases differ (`described_classes`:
    descriptions()) and this one differs in another way. A class that does not say it covers wrong answers only: a
    case that stops the helper, or has an answer that cannot be read, is a new failure, under class R too. The
    report's `differences` describes every failing case.
    """
    failing, report = judge.failing(stored, outcomes)
    varies = set(recorded.get("R", ()))
    report["differences"] = {ident: described(stored[ident], outcomes[ident],
                                              report["semantic_failures"].get(ident, ()))
                             for ident in sorted(failing)}
    listed = {ident for members in recorded.values() for ident in members}
    if not listed <= set(stored):
        raise ValueError(f"{row.name}: known_differences.json names ids the list does not have: "
                         f"{sorted(listed - set(stored))[:10]}")
    expected_failing = listed - varies
    new, fixed = (failing - varies) - expected_failing, expected_failing - (failing - varies)
    for name, members in recorded.items():
        entry = described_classes.get(name, {})
        for ident in failing.intersection(members):
            parts = report["differences"][ident]
            if not covers(entry, parts) and ("difference" in entry or parts[0].startswith(NO_ANSWER)):
                new.add(ident)
    varying = recheck.varying(sorted(new | fixed), judge, outcomes) if new or fixed else set()
    return failing, report, new - varying, fixed - varying, varying


def statistics_verdict(row, rows, answers, prometheus, outcomes, failing, varying, recorded, recorded_statistics,
                       classes):
    """Compare the sample statistics of one replay with Prometheus's; the verdict judges the JUDGED figures.

    A case is compared when its answer is a success that passes (it is not in `failing`, and `answers`, Prometheus's
    answers by id, does not hold an error), it has no storage fault, and it is neither recorded under class R nor
    found varying in this replay. The figures of a wrong answer, of storage reads that fail at other points, or of a
    query that stopped at an error describe each engine's own order of work, and the Agent prints statistics only
    with a successful answer. `prometheus` holds the oracle's figures by id, `outcomes` the helper's answers by id.
    Returns the summary, with the cases that differ and that `recorded_statistics` ({class: [ids]}) does not list, and
    the listed ones that are equal now. A listed case must differ in exactly the figures of its class (`classes`, the
    descriptions). A case with figures on one side only differs in all. Every helper answer of a query that ran must
    hold the statistics (engine_statistics), compared or not. The summary's `coverage` names a list that compares no
    case without `statistics_exempt`, or one that has it and compares some.
    """
    by_id = {case["request"]["id"]: case for case in rows}
    listed = {ident: name for name, members in recorded_statistics.items() for ident in members}
    stale = [ident for ident in listed if ident not in by_id or by_id[ident]["faults"] or row.statistics_exempt
             or answers[ident]["kind"] == "error" or any(ident in members for members in recorded.values())]
    if stale:
        raise ValueError(f"{row.name}: the statistics record names ids that the list never compares (no such case, "
                         f"a storage fault, an error answer, an answer difference, or an exempt list): "
                         f"{sorted(stale)[:10]}")
    # A helper that prints no statistics must fail also where nothing is compared.
    engine = {case["request"]["id"]: engine_statistics(outcomes[case["request"]["id"]]) for case in rows}
    summary = {"compared": 0, "equal": dict.fromkeys(STATISTICS, 0), "exempt": row.statistics_exempt or None,
               "not_compared": {"answer": 0, "fault": 0, "R": 0, "error": 0}, "new_failures": [],
               "now_passing": {}, "coverage": None}
    differences = []
    varies = set(recorded.get("R", ())) | set(varying)
    for case in rows:
        ident = case["request"]["id"]
        reason = ("answer" if ident in failing else "fault" if case["faults"] else "R" if ident in varies else None)
        if reason is None:
            # Both sides mark an error with kind "error"; a passing answer makes them agree.
            errors = (answers[ident]["kind"] == "error", outcomes[ident].get("result", {}).get("kind") == "error")
            if errors[0] != errors[1]:
                raise ValueError(f"{row.name}: {ident} passed, but only one engine answered an error")
            reason = "error" if errors[0] else None
        if reason is not None:
            summary["not_compared"][reason] += 1
            continue
        expected, actual = prometheus[ident], engine[ident]
        summary["compared"] += 1
        if expected is not None and actual is not None:
            for figure, mine, theirs in zip(STATISTICS, actual, expected):
                summary["equal"][figure] += mine == theirs
        apart = statistics_apart(expected, actual)
        if apart:
            differences.append({"id": ident, "prometheus": expected, "engine": actual, "figures": apart})
            if ident not in listed or apart != classes[listed[ident]]["figures"]:
                summary["new_failures"].append(ident)
        elif ident in listed:
            summary["now_passing"][ident] = listed[ident]
    if row.statistics_exempt and summary["compared"]:
        summary["coverage"] = (f"the row's statistics_exempt says \"{row.statistics_exempt}\", but the list compares "
                               f"{summary['compared']} cases now: remove statistics_exempt from the row")
    elif not row.statistics_exempt and not summary["compared"]:
        summary["coverage"] = (f"the list compares the statistics of no case (not compared: "
                               f"{summary['not_compared']}): find why, or give the reason in the row's "
                               f"statistics_exempt")
    return summary, differences


def _query_text(request):
    if "query" in request:
        return request["query"]
    return base64.b64decode(request["query_bytes"]).decode("utf-8", "backslashreplace")


def statistics_message(rows, statistics, differences, shown=10):
    """The statistics part of a failure message: every id, and the first `shown` new ones with their figures."""
    new, now_passing = statistics["new_failures"], statistics["now_passing"]
    message = f"statistics: {statistics['coverage']}. " if statistics["coverage"] else ""
    if new or now_passing or not message:
        message += (f"statistics: {len(new)} cases whose {' or '.join(JUDGED)} differs from Prometheus's in a way that "
                    f"the \"statistics\" record of known_differences.json does not list: {new}; {len(now_passing)} "
                    f"listed cases are now equal: {now_passing}. ")
    if new:
        datasets = {rows[index]["request"]["id"]: f"dataset-{number}"
                    for number, members in enumerate(case_capture.dataset_groups(rows)) for index in members}
        requests = {case["request"]["id"]: case["request"] for case in rows}
        figures = {difference["id"]: difference for difference in differences}
        details = []
        for ident in new[:shown]:
            request, difference = requests[ident], figures[ident]
            when = (f"instant at {request.get('time_ms', 0)} ms" if request["mode"] == "instant" else
                    f"range {request['start_ms']}..{request['end_ms']} ms step {request['step_ms']} ms")
            values = [dict(zip(STATISTICS, side or ())) for side in (difference["prometheus"], difference["engine"])]
            apart = ", ".join(f"{figure}: Prometheus {values[0].get(figure)}, engine {values[1].get(figure)}"
                              for figure in difference["figures"])
            details.append(f"{ident}: {_query_text(request)!r} ({request['profile']}, {when}, {datasets[ident]}): "
                           f"{apart}")
        message += "First new ones: " + "; ".join(details) + ". "
    return message


def ask_oracle(oracle, rows, task, statistics=None, seconds=1800):
    """One more run of the oracle outside a capture: its answers to `rows` by id, through files in `task`.

    With a dict `statistics`, Prometheus's sample statistics of each case go there (case_capture.read_answers).
    A run that takes longer than `seconds` ends with subprocess.TimeoutExpired.
    """
    path, answers = task / "asked-inputs.jsonl", task / "asked-original.jsonl"
    for each in (path, answers):
        each.unlink(missing_ok=True)  # the files of the previous ask
    order = case_capture.write_input(path, rows)
    with answers.open("xb") as stdout:
        done = subprocess.run([str(oracle), "--cases", str(path)], stdout=stdout, stderr=subprocess.PIPE,
                              timeout=seconds, check=False)
    if done.returncode:
        raise RuntimeError(f"asking the oracle again failed: {done.stderr.decode(errors='replace')[-400:]}")
    # The caller checks each answer; any construction error may come back, as the capture allowed it.
    results = case_capture.read_answers(answers, rows, order, construction_errors=True,
                                        result_validator=lambda document: None, statistics=statistics)["results"]
    return {result["id"]: result for result in results}


def oracle_asker(oracle, rows, task, seconds=1800):
    """The `ask` of a Recheck: one more run of the oracle, of at most `seconds`, for the cases with the given ids."""
    by_id = {case["request"]["id"]: case for case in rows}
    made_by = case_capture.sha(oracle)

    def ask(ids):
        # The oracle is shared with other runs, which rebuild it when its sources change.
        if case_capture.sha(oracle) != made_by:
            raise RuntimeError("the oracle changed while this replay was running; run it again")
        return ask_oracle(oracle, [by_id[ident] for ident in ids], task, seconds=seconds)

    return ask


def rerun_hint(name, page_size, options=()):
    """The command that runs this list again at this page size and keeps its evidence; `options` are the run's
    rerun options (conftest.rerun_options)."""
    return (f"Run it again keeping the evidence: python3 -m pytest tests/promql-conformance/test_conformance.py "
            f"-k 'test_case_list[page{page_size}-{name}]' --promql-pages {page_size}"
            f"{''.join(' ' + word for word in options)} --promql-keep")


def by_difference(new, differences, requests, described_classes):
    """The new failures of a message by how they differ, as JSON lists to copy into known_differences.json.

    Each difference names the class of `described_classes` that covers it, if one does. `requests` holds the text
    difference.request_text of each case.
    """
    groups = {}
    for ident in sorted(new):
        fits = next((name for name, entry in described_classes.items()
                     if covers(entry, differences[ident], requests[ident])), "no class")
        groups.setdefault((fits, "; ".join(differences[ident])), []).append(ident)
    return "".join(f"[{fits}] {text}: {json.dumps(idents)}. " for (fits, text), idents in sorted(groups.items()))


def failure_message(name, page_size, new, now_passing, evidence, keep, options=(), statistics="", differences=""):
    """The message of a replay whose failing ids differ from the record; it names the evidence when the run keeps it.

    `differences` says how the new failures differ (by_difference).
    `statistics` is the statistics part (statistics_message), when the statistics differ from their record.
    """
    message = f"{name} at page size {page_size}: "
    if new or now_passing or not statistics:
        message += (f"{len(new)} cases fail that known_differences.json does not list with this difference: "
                    f"{sorted(new)}; "
                    f"{len(now_passing)} listed cases now pass: {now_passing}. {differences}")
    message += statistics
    if keep:
        message += f"Evidence: {evidence} (report.json there names each failing case and where it differs). "
    return message + rerun_hint(name, page_size, options)


def stored_answers(name, rows, results):
    """Prometheus's stored answers by id, exactly one for each case of `rows`.

    The verdict compares only the ids that have an answer and reports every case as compared, so a missing answer
    would pass unnoticed.
    """
    stored = {result["id"]: result for result in results}
    ids = [case["request"]["id"] for case in rows]
    known = set(ids)
    missing = [ident for ident in ids if ident not in stored]
    extra = [ident for ident in stored if ident not in known]
    if missing or extra or len(stored) != len(results) or len(known) != len(ids):
        raise ValueError(f"{name}: the stored answers are not one per case ({len(results)} answers, {len(ids)} cases; "
                         f"first missing: {missing[:1]}, first extra: {extra[:1]})")
    return stored


def replay(row, reference, binary, oracle, page_sizes, output, keep=False, options=()):
    """Replay one capture at each page size below `output`, from one loaded reference; one summary per page size."""
    started = time.monotonic()
    if not page_sizes or any(type(size) is not int or size < 1 for size in page_sizes) or (
            len(set(page_sizes)) != len(page_sizes)):
        raise ValueError(f"page sizes must be distinct positive integers, got {page_sizes}")
    reference = directory(reference)
    binary = Path(binary).resolve(strict=True)
    task = directory(tempfile.mkdtemp(prefix="case-list-replay-", dir=directory(output)))
    # The capture binds the cases to Prometheus's answers; regenerating the list here would only repeat that work.
    rows = case_capture.read_inputs(reference)
    prometheus = {}
    rows, expected = case_capture.load_reference(reference, rows, construction_errors=row.construction_errors,
                                                 result_validator=row.validator, oracle=oracle, statistics=prometheus)
    stored = stored_answers(row.name, rows, expected["results"])
    judge = Judge(row, rows, stored, oracle, task)
    # A row's own comparator checks the answers it is given; the others rely on the check made on arrival.
    recheck = Recheck(stored, oracle_asker(oracle, rows, task),
                      (lambda document: None) if row.comparator else checked_results)
    described_classes, described_statistics = descriptions(), descriptions(statistics=True)
    recorded = known_differences().get(row.name, {})
    recorded_statistics = statistics_differences().get(row.name, {})
    classes = {ident: name for name, members in recorded.items() for ident in members}
    requests = {case["request"]["id"]: request_text(case["request"], _query_text(case["request"])) for case in rows}
    summaries, setup, encoded = [], round(time.monotonic() - started, 1), {}
    for page_size in page_sizes:
        began = time.monotonic()
        page = task / f"page{page_size}"
        page.mkdir()
        outcomes = {outcome["id"]: outcome for outcome in run_helper(binary, rows, page_size, page, encoded)}
        asked = sum(recheck.asked.values())
        failing, report, new, fixed, varying = decide(row, judge, recheck, stored, outcomes, recorded,
                                                     described_classes)
        statistics, differences = statistics_verdict(row, rows, stored, prometheus, outcomes, failing, varying,
                                                     recorded, recorded_statistics, described_statistics)
        changed = bool(new or fixed or statistics["new_failures"] or statistics["now_passing"]
                       or statistics["coverage"])
        summary = {"list": row.name, "page_size": page_size, "cases": len(rows), "failing": len(failing),
                   "recorded": len(set(classes) - set(recorded.get("R", ()))), "new_failures": sorted(new),
                   "now_passing": {ident: classes[ident] for ident in sorted(fixed)},
                   "varying": sorted(varying), "bit_differences": len(report["bitwise_differences"]),
                   "oracle_asks": sum(recheck.asked.values()) - asked,
                   "unsupported_reasons": Counter(base64.b64decode(reason).decode("utf-8", "backslashreplace")
                                                  for reason in report["open"].values()),
                   "statistics": statistics,
                   "seconds": round(time.monotonic() - began, 1), "setup_seconds": setup, "evidence": str(page)}
        if changed:
            summary["message"] = failure_message(
                row.name, page_size, new, summary["now_passing"], page, keep, options,
                statistics_message(rows, statistics, differences)
                if statistics["new_failures"] or statistics["now_passing"] or statistics["coverage"] else "",
                by_difference(new, report["differences"], requests, described_classes))
        (page / "report.json").write_text(json.dumps(summary | {"failing_ids": sorted(failing),
                                                                "differences": report["differences"],
                                                                "semantic_failures": report["semantic_failures"],
                                                                "open": report["open"],
                                                                "bitwise_differences": report["bitwise_differences"],
                                                                "statistics_differences": differences},
                                                     indent=1) + "\n")
        if not (changed or varying or keep):
            # The helper's input and output of a clean replay are large and tell nothing more than report.json.
            for path in (*page.glob("requests*.jsonl"), *page.glob("candidate*.jsonl")):
                path.unlink()
        summaries.append(summary)
    return summaries
