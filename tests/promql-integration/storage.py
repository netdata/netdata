# SPDX-License-Identifier: GPL-3.0-or-later
"""The Agent's storage fixture (-W promql-dbengine-storage), one codec's phases at a time.

Each phase is a process of the Agent in a private directory, whose logs and storage files stay there. The tests in
test_agent.py run the phases; performance.py and calibrate.py use the helpers of this module.
"""

from collections import Counter
import hashlib
import json
import os
import shlex
import subprocess
import time

import places

REPO = places.REPOSITORY
PHASES = ("write", "read", "census", "append", "journal-order")
# The phases that share one fixture directory, in the order they must run.
CHAINED = PHASES[:4]
# The longest a phase may run; the read phase of a Debug build takes about a second.
PHASE_SECONDS = 600
FAULT_CASES = {
    "warm-success",
    "cancel-before-open",
    "cancel-point",
    "cold-success",
    "cancel-worker-view",
    "private-collision-success",
}
COLLECTION_CASES = {(name, tier) for name in [
    "mixed-ordinary", "mixed-counter", "negative-extrema", "partial-gap",
] for tier in range(1, 5)} | {
    ("all-gap-reset", 1), ("after-gap-reset", 1), ("mixed-gauge-start", 0), ("mixed-counter-start", 0),
    ("raw-counter", 0), ("raw-reset", 0), ("raw-new-cadence", 0),
    ("ordinary-backfill", 1), ("coarse-backfill", 2),
}
QUERY_CASES = {
    "legacy-start", "anchored-start", "alias-common-basis", "aliases-logical", "empty-grid", "reset",
    "positive-counter", "legacy-negative", "legacy-absolute", "gauge", "reserved-chart-labels", "backed-quantile",
    "average-overlap", "average-overlap-anchor", "average-forward", "rate-overlap", "gauge-off-grid",
    "empty-units", "coarse-fine",
    "average-sparse", "average-sparse-overlap", "minimum-sparse-reset", "stale-selector",
    "before-stale", "after-stale", "timestamp-before-stale", "timestamp-after-stale",
    "timestamp-own-range", "ranges-common-basis", "legacy-window", "two-windows", "two-windows-anchor",
    "two-windows-seam",
    "last-across-stale", "timestamp-of-last", "present-across-stale", "count-across-stale",
    "present-only-stale", "count-only-stale", "changes-across-stale", "resets-across-stale",
    "gap-prefix", "reset-gap-prefix", "fine-coarse-fine", "fine-coarse-first", "fine-coarse-last",
    "fine-coarse-negative", "fine-coarse-absolute", "fine-coarse-native", "fine-coarse-alias", "fine-coarse-replay",
    "fine-coarse-anchor-window",
}
QUERY_CASES |= {f"checkpoint-{mode}-{pages}" for mode in ("native", "legacy")
                for pages in (16, 17, 33, 129, 513, 2049)}
QUERY_CASES |= {"checkpoint-short", "checkpoint-long"}
QUERY_CASES |= {"checkpoint-reset-gap", "checkpoint-reset-gap-alias", "checkpoint-negative", "checkpoint-absolute"}
DISCOVERY_CASES = {"negative", "reversed", "between-seconds", "zero", "positive-wide", "full-clock", "future-wide"}
# The cases that the crate netdata-agent also runs on its fake Agent: src/crates/netdata-agent/src/cases.rs.
AGENT_CASES = {
    "a_walk_finds_the_host_once",
    "a_host_is_found_by_its_guid",
    "an_open_host_is_not_removed",
    "a_host_that_is_removed_now_is_busy",
    "a_host_opens_when_its_contexts_are_loaded",
    "a_replaced_host_is_another_one",
    "a_host_has_a_name_and_labels",
    "walks_keep_the_order",
    "a_context_is_found_by_its_id",
    "a_walk_goes_on_from_a_deleted_metric",
    "a_walk_meets_what_is_added",
    "a_metric_alone_keeps_its_parents",
    "keys_are_equal_for_the_same_instance",
    "an_instance_has_texts",
    "more_labels_than_expected_are_read",
    "one_label_is_asked_by_its_name",
    "a_text_stays_after_a_change",
    "labels_are_loaded_when_they_are_read",
    "labels_are_loaded_when_one_is_asked",
    "a_stop_ends_the_load_of_labels",
    "labels_can_fail_to_load",
    "a_deleted_context_stays_for_who_holds_an_instance",
    "a_metric_has_a_uuid_a_name_and_a_kind",
    "a_metric_without_a_uuid_has_no_info",
    "the_flag_for_no_data_is_seen_at_each_level",
    "names_of_the_prometheus_exporter",
    "a_new_counter_is_read_from_anywhere",
    "an_old_counter_is_read_from_anywhere",
    "a_series_has_two_cursors",
    "a_group_has_two_series",
    "cursors_of_a_new_counter_take_turns",
    "cursors_of_an_old_counter_take_turns",
    "a_cursor_of_a_new_counter_is_asked_far_then_near",
    "a_cursor_of_an_old_counter_is_asked_far_then_near",
    "a_new_counter_goes_on_after_a_skip",
    "an_old_counter_goes_on_after_a_skip",
    "a_counter_that_restarts_goes_on_after_a_skip",
    "a_late_cursor_of_a_new_counter",
    "a_late_cursor_of_an_old_counter",
    "a_late_cursor_of_a_counter_that_restarts",
    "a_late_cursor_of_a_counter_in_both_formats",
    "a_new_counter_is_released_to_each_place",
    "an_old_counter_is_released_to_each_place",
    "a_counter_that_goes_down_is_released_to_each_place",
    "a_counter_that_is_turned_up_is_released_to_each_place",
    "a_counter_in_both_formats_is_released_to_each_place",
    "a_counter_that_restarts_is_released_to_each_place",
    "cursors_side_by_side_do_not_disturb_each_other",
    "a_release_after_a_replay_goes_into_the_window",
    "a_release_after_a_replay_goes_to_the_next_page",
    "a_finer_tier_without_the_end_of_a_coarse_slot_keeps_its_interval",
    "two_releases_before_a_hole_lose_nothing",
    "a_page_goes_with_its_last_sample",
    "a_page_goes_with_its_last_sample_when_only_the_ends_are_kept",
    "samples_are_given_up_while_they_are_read",
    "samples_are_given_up_while_only_the_ends_are_kept",
    "a_stop_leaves_the_page_that_is_there",
    "a_new_counter_ends_at_a_damaged_slot",
    "an_old_counter_ends_at_a_damaged_slot",
    "the_cost_of_a_new_counter",
    "the_cost_of_an_old_counter",
    "the_cost_of_a_gauge",
    "one_tier_can_be_asked_for",
    "a_coarse_tier_is_chosen_when_it_is_fine_enough",
    "a_coarse_tier_is_chosen_until_it_is_too_old",
    "a_fine_tier_serves_the_end_of_a_coarse_one",
    "a_coarse_tier_with_another_cadence_before_is_not_chosen",
    "a_window_holds_its_pages",
    "a_window_holds_the_pages_of_its_ends",
    "a_replay_goes_on_after_a_hole",
    "an_empty_slot_ends_what_is_read_at_once",
    "a_replay_goes_over_the_end_of_a_coarse_slot",
    "a_counter_goes_over_three_tiers",
    "a_sum_of_no_samples_is_not_an_empty_slot",
    "random_calls_agree_with_one_plain_read",
}
METADATA_REF_CASES = {
    "retiring-chart-stored-row",
    "destroyed-chart-outside-retention",
    "immutable-source-views",
    "labels-of-one-moment",
    "labels-of-the-next-query",
    "moved-chart-found-once",
    "archived-cold",
    "archived-hit",
    "names-one-context",
    "names-archived-unloaded",
    "names-first-witness",
    "names-later-tier-witness",
    "names-retention-hole",
    "names-no-retention",
}
CONTEXT_FILTER_CASES = {
    "exact",
    "alias-collision",
    "absent-key",
    "embedded-nul",
    "one-alias-must-match-all",
    "context-and-alias",
    "one-name-survives",
    "both-names-excluded",
    "dimension-equal",
    "dimension-excluded",
    "host-excluded",
    "metric-without-uuid",
    "readiness-before-filter",
}
DESCRIPTION_CASES = {"archived-description-unloaded", "description-no-samples", "description-updated-strings",
                     "description-deleted-metric", "description-deleted-instance", "description-deleted-context",
                     "description-no-dimensions", "description-both-types", "description-enough"}
MOVED_CHART_CASES = {"before", "moved", "worker", "rotation", "child-disconnected", "returned", "clean-up",
                     "collected-again"}
FLAGGED_CHART_CASES = {"new", "expired"}
API_HANDLER_CASES = {
    "scalar",
    "live-gauge",
    "counter-absolute",
    "counter-legacy",
    "fleet-aliases",
    "form-body-priority",
    "range",
    "tier-form-priority",
    "tier-empty",
    "tier-negative",
    "tier-trailing-byte",
    "tier-out-of-range",
    "range-end-order",
    "range-zero-step",
    "range-type",
    "range-submillisecond",
    "empty-query",
    "time-wrapper",
    "limit-before-time",
    "timeout-before-lookback",
    "lookback-unwrapped",
    "expired-timeout",
    "expired-parse-first",
    "stats-warning",
    "reject-shaping",
    "label-values",
    "label-unescaped",
    "label-name-before-limit",
    "label-nul-rune",
    "label-get-only",
    "labels-limit",
    "values-union",
    "values-sorted",
    "series-requires-match",
    "series-limit-before-match",
    "series-form-error-first",
    "series-empty-guard",
    "labels-empty-guard",
    "selector-syntax-before-guard",
    "discovery-reversed",
    "execution-error-drops-infos",
    "caller-expired",
    "caller-expired-before-parse",
    "caller-keeps-uri-deadline",
    "cancel-on-registration",
    "pooled-release",
    "stopping",
    "metadata-alias",
    "metadata-exact",
    "metadata-missing",
    "metadata-zero",
    "metadata-negative",
    "metadata-one",
    "metadata-per-zero",
    "metadata-ignore-time",
    "metadata-max",
    "metadata-min",
    "metadata-plus",
    "metadata-duplicate",
    "metadata-overflow",
    "metadata-underflow",
    "metadata-invalid",
    "metadata-space",
    "metadata-nul",
    "metadata-per-invalid",
    "metadata-get-only",
    "metadata-cancel",
    "metadata-zero-unfiltered",
    "metadata-zero-per-invalid",
    "metadata-zero-cancel",
}
MQTT_SOURCE_CASES = {"short-8193", "short-1000000", "timeout-release", "reconnect-purge", "read-error-stops",
                     "compact-partial", "wire-limits"}
ACLK_SOURCE_CASES = {"plain-0", "plain-8191", "plain-8192", "plain-8193", "plain-1000000",
                     "gzip-0", "gzip-8193", "gzip-1000000", "long-prefix"}
NATIVE_CASES = {"plain-close", "plain-keepalive", "gzip-close", "gzip-keepalive"}
OPERATION_CASES = {"socket-close", "cancel-id", "retired-id-same-fd", "watcher-retirement", "shutdown-admission"}
API_HANDLER_CASES |= {
    'names-bounds',
    'names-future',
    'names-subsecond',
    'names-negative',
    'names-mixed-union',
    'names-exact',
    'names-fallback',
    'names-reversed',
    'names-conjunction-empty',
    'names-fallback-empty',
    'names-limit',
    'names-union',
    'names-regex',
    'names-original',
}
API_ROUTE_CASES = API_HANDLER_CASES - {"pooled-release", "stopping"}
# The rows of the read phase that only have a name: the key of the name, and the names.
READ_CASES = {
    "storage_fault": FAULT_CASES,
    "query_case": QUERY_CASES,
    "discovery_case": DISCOVERY_CASES,
    "agent_case": AGENT_CASES,
    "metadata_ref_case": METADATA_REF_CASES,
    "context_filter_case": CONTEXT_FILTER_CASES,
    "metadata_description_case": DESCRIPTION_CASES,
    "moved_chart_case": MOVED_CHART_CASES,
    "flagged_chart_case": FLAGGED_CHART_CASES,
    "gzip_case": {"interrupted"},
    "aclk_source_case": ACLK_SOURCE_CASES,
    "native_case": NATIVE_CASES,
    "mqtt_source_case": MQTT_SOURCE_CASES,
    "operation_case": OPERATION_CASES,
    "api_handler_case": API_HANDLER_CASES,
    "api_route_case": API_ROUTE_CASES,
    "same_page_readers": {"shared", "private"},
    "grown_page": {"gauge", "counter"},
    "cursor_peers": {"first-tier", "second-tier"},
    "storage_geometry": {"singleton-intervals"},
}


def sha256(path):
    value = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            value.update(block)
    return value.hexdigest()


def sources_below(directory, suffixes, recursive=False):
    sources = sorted(path for path in (directory.rglob("*") if recursive else directory.glob("*"))
                     if path.suffix in suffixes)
    if not sources:
        raise FileNotFoundError(f"no sources in {directory}")
    return sources


def source_binding():
    """The digest of every source that a result of these checks depends on. A source that is not there is an error."""
    sources = []
    for directory in ("src/database/engine", "src/web/api/promql", "src/database/contexts"):
        sources += sources_below(REPO / directory, {".c", ".h", ".cc"})
    crates = REPO / "src/crates"
    sources += [crates / "Cargo.toml", crates / "Cargo.lock"]
    for crate in ("promql-engine", "netdata-promql", "netdata-agent", "c-header", "go-compat/go-regex",
                  "go-compat/go-std"):
        sources += [crates / crate / "Cargo.toml", *sources_below(crates / crate / "src", {".rs"}, recursive=True)]
    sources += [crates / crate / "build.rs" for crate in ("netdata-promql", "netdata-agent")]
    sources += [
        REPO / name
        for name in [
            "src/daemon/main.c",
            "src/daemon/daemon-shutdown.c",
            "src/database/storage-engine.h",
            "src/database/rrddim-collection.c",
            "src/database/sqlite/sqlite_metadata.c",
            "src/database/sqlite/sqlite_aclk.c",
            "src/database/rrddim-collection.h",
            "src/database/rrddim.c",
            "src/database/rrddim.h",
            "src/database/rrddim-backfill.c",
            "src/database/rrddim-backfill.h",
            "src/database/rrdset-collection.c",
            "src/database/rrdset-collection.h",
            "src/database/rrdset-index-id.c",
            "src/database/rrdset-index-id.h",
            "src/database/rrdset-index-name.c",
            "src/database/rrdhost.c",
            "src/database/rrdhost.h",
            "src/database/rrdhost-rust.c",
            "src/database/rrdlabels.c",
            "src/database/rrdlabels.h",
            "src/libnetdata/storage-point.h",
            "src/libnetdata/storage_number/storage_number.c",
            "src/libnetdata/storage_number/storage_number.h",
            "src/libnetdata/aral/aral.c",
            "src/libnetdata/dictionary/dictionary-traversal.c",
            "packaging/cmake/Modules/NetdataSourceLists.cmake",
            "packaging/cmake/Modules/NetdataOptions.cmake",
            "packaging/cmake/Modules/NetdataRust.cmake",
            "tests/promql-integration/storage.py",
            "packaging/cmake/Modules/NetdataDaemon.cmake",
            "src/database/rrdlabels.c",
            "src/database/rrdlabels.h",
            "src/web/server/web_client.c",
            "src/web/server/web_client.h",
            "src/web/api/http_header.c",
            "src/web/api/web_api.c",
            "src/web/api/web_api_v1.c",
            "src/web/api/web_api.h",
            "src/web/server/web_client_cache.c",
            "src/web/server/web_client_cache.h",
            "src/libnetdata/query_progress/progress.c",
            "src/libnetdata/query_progress/progress.h",
            "src/database/sqlite/sqlite_context.c",
            "src/database/sqlite/sqlite_context.h",
            "src/aclk/mqtt_websockets/mqtt_ng.c",
            "src/aclk/mqtt_websockets/mqtt_ng.h",
            "src/aclk/mqtt_websockets/mqtt_wss_client.c",
            "src/aclk/mqtt_websockets/mqtt_wss_client.h",
            "src/aclk/mqtt_websockets/common_public.h",
            "src/aclk/mqtt_websockets/ws_client.c",
            "src/aclk/aclk_query.c",
            "src/aclk/aclk_tx_msgs.c",
            "src/aclk/aclk_tx_msgs.h",
        ]
    ]
    return {str(path.relative_to(REPO)): sha256(path) for path in sources}


def safe_parent(path):
    value = path.resolve(strict=True)
    if not value.is_dir() or len(value.parts) < 4 or len(str(value)) < 10:
        raise RuntimeError(f"unsafe fixture parent: {path}")
    return value


def private_directory(path):
    """`path`, resolved, when it is a directory that only this user can enter; else RuntimeError."""
    value = safe_parent(path)
    if value.stat().st_uid != os.getuid() or value.stat().st_mode & 0o077:
        raise RuntimeError(f"not a private directory of this user: {path}")
    return value


def make_fixture(parent, codec):
    root = parent / codec
    root.mkdir(mode=0o700)
    root = safe_parent(root)
    if root.parent != parent or root.stat().st_uid != os.getuid() or root.stat().st_mode & 0o077:
        raise RuntimeError("fixture ownership or permissions differ from the required private directory")
    names = ["cache", "lib", "log", "config", "stock", "web", "plugins"]
    for name in names:
        (root / name).mkdir(mode=0o700)
    for tier in range(5):
        (root / "cache" / f"storage-tier{tier}").mkdir(mode=0o700)
    (root / ".promql-fixture").write_text("isolated-promql-fixture\n")
    directories = [("cache", "cache"), ("lib", "lib"), ("log", "log"), ("config", "config"),
                   ("stock config", "stock"), ("stock data", "stock"), ("web", "web"), ("plugins", "plugins")]
    config = "[directories]\n" + "".join(f"    {key} = {safe_parent(root / name)}\n" for key, name in directories)
    config += (
        "[db]\n    mode = ram\n    storage tiers = 1\n    dbengine page cache size = 16MiB\n"
        "    dbengine extent cache size = 16MiB\n"
    )
    config += (
        "[health]\n    enabled = no\n[registry]\n    enabled = no\n[cloud]\n    enabled = no\n[global]\n"
        "    libuv worker threads = 16\n"
    )
    (root / "config/netdata.conf").write_text(config)
    return root


# Metric 2 changes from ordinary to counter and back twice in the stored fixture.
CENSUS_REQUESTS = [
    ("92d6da9f-4a6c-43c5-9dd5-000000000002", 0, 1699999990, 1700000265),
    ("92d6da9f-4a6c-43c5-9dd5-000000000002", 1, 1700000010, 1700002570),
    ("92d6da9f-4a6c-43c5-9dd5-000000000001", 4, 1700003600, 1700007200),
    ("92d6da9f-4a6c-43c5-9dd5-000000009999", 1, 1700000010, 1700000100),
]


def check_census(rows, codec):
    if len([row for row in rows if row.get("storage_phase") == "census" and row["errors"] == 0]) != 1:
        raise RuntimeError("page census did not complete")
    census = [row for row in rows if "census" in row]
    if {row["census"] for row in census} != set(range(1, len(CENSUS_REQUESTS) + 1)):
        raise RuntimeError("page census request roster differs")
    for i, (_, tier, first, last) in enumerate(CENSUS_REQUESTS, 1):
        records = [row for row in census if row["census"] == i]
        summary = records.pop()
        if summary["kind"] != "summary" or summary["tier"] != tier or summary["error"]:
            raise RuntimeError(f"missing census summary for request {i}")
        position, formats, kinds = first, [], set()
        for row in records:
            if row["first"] != position or not position <= row["last"] <= last:
                raise RuntimeError(f"overlapping or missing census coverage for request {i}")
            position = row["last"] + 1
            kinds.add(row["kind"])
            if row["kind"] == "page":
                if not (row["page_first"] - row["cadence"] < row["first"] and row["last"] <= row["page_last"]
                        and row["cadence"] == (1, 10, 3600, None)[i - 1]):
                    raise RuntimeError(f"invalid physical page geometry for request {i}")
                if not formats or formats[-1] != row["format"]:
                    formats.append(row["format"])
        raw = 0 if codec == "array" else 2
        if (
            position != last + 1
            or formats != ([raw, raw + 3, raw, raw + 3], [1, 4, 1, 4], [4], [])[i - 1]
            or (i == 1 and "outside-retention" not in kinds)
            or (
                i == 2
                and ("gap" in kinds or not any(r["kind"] == "page" and r["first"] < r["page_first"] for r in records))
            )
            or (i == 4 and kinds != {"unknown-retention"})
        ):
            raise RuntimeError(f"unexpected stored format or coverage for census request {i}: {kinds}, {formats}")


def phase_failure(rows, result, codec, phase, root):
    """The error of a failed phase: the rows with errors, and each panic with the line of its message."""
    lines = (root / f"{phase}.stderr").read_text(errors="replace").splitlines()
    panics = [line for i, first in enumerate(lines) if "panicked" in first for line in lines[i:i + 2]]
    failed = [json.dumps(row) for row in rows if row["errors"]]
    return RuntimeError("\n".join([f"{codec}/{phase} failed with exit code {result}; retained logs in {root}",
                                   *failed, *panics]))


def check_journal_order(rows, result, codec, root):
    cases = [row for row in rows if "journal_order_case" in row]
    page_cases = [row for row in rows if "journal_page_case" in row]
    if (result or len(rows) != 5 or len(cases) != 3 or len(page_cases) != 1
            or page_cases[0]["journal_page_case"] != "selection-expiry" or page_cases[0]["checks"] != 12
            or {row["journal_order_case"] for row in cases} != {"unchecked", "checked", "demand"}
            or any(row["errors"] for row in rows)
            or any(row.get("found", 1) != 1 for row in cases)):
        raise phase_failure(rows, result, codec, "journal-order", root)


def check_rows(rows, result, codec, phase, root):
    """The closed set of cases of the write, read and append phases."""
    # A failed row can keep others from being written, so it comes before what is missing.
    if any(row["errors"] for row in rows):
        raise phase_failure(rows, result, codec, phase, root)
    # The 40 pages of 20 metrics share one extent. The look-ahead of one demand read caches them all, or in two stages.
    # A page that collides with a cached one stays with its own demand read.
    peers = [tuple(row[key] for key in ("extent_peers", "metrics", "pages", "demand_reads", "errors"))
             for row in rows if "extent_peers" in row]
    expected_peers = [("shared", 20, 40, 1, 0), ("staged", 20, 40, 2, 0), ("collision", 2, 4, 3, 0)] \
        if phase == "read" else []
    if peers != expected_peers:
        raise RuntimeError(f"{codec}/{phase}: the shared extent read differs: {peers}")
    singletons = [row for row in rows if "storage_singleton" in row]
    expected_singletons = {(kind + "-" + cache, tier) for kind in ["known", "default"]
                           for cache in ["cold", "warm"] for tier in range(5)} if phase == "read" else set()
    if phase == "read":
        expected_singletons |= {(kind + "-" + cache, 0) for kind in ["known", "default"]
                                for cache in ["journal", "journal-warm"]}
    windows = [row for row in rows if "retained_window" in row]
    expected_windows = [{"retained_window": True, "exit_cases": 5, "errors": 0}] if phase == "read" else []
    anchor_windows = [row for row in rows if "anchor_window" in row or "anchor_hot_window" in row]
    expected_anchors = (
        [{"anchor_window": True, "errors": 0}, {"anchor_hot_window": True, "errors": 0}]
        if phase == "read"
        else []
    )
    overlaps = [row for row in rows if "window_overlap" in row]
    expected_overlap = [{"window_overlap": True, "errors": 0}] if phase == "read" else []
    if windows != expected_windows or overlaps != expected_overlap or anchor_windows != expected_anchors:
        raise RuntimeError("retained PGC window coverage differs")
    collections = [row for row in rows if "collection_case" in row]
    expected_collections = COLLECTION_CASES if phase == "read" else set()
    for key, names in READ_CASES.items():
        found = Counter(row[key] for row in rows if key in row)
        if found != Counter(names if phase == "read" else ()):
            raise RuntimeError(f"{codec}/{phase}: the {key} rows differ: {found}")
    if (
        result
        or len(rows)
        != 36
        + len(expected_peers)
        + len(expected_windows)
        + len(expected_anchors)
        + len(expected_overlap)
        + len(expected_singletons)
        + len(expected_collections)
        + (sum(map(len, READ_CASES.values())) if phase == "read" else 0)
        or {(row["storage_singleton"], row["tier"]) for row in singletons} != expected_singletons
        or {(row["collection_case"], row["tier"]) for row in collections} != expected_collections
        or any(row["releases"] != 1 for row in rows if "mqtt_source_case" in row)
    ):
        raise phase_failure(rows, result, codec, phase, root)


class Storage:
    """The storage phases of one codec, in a private directory of their own. Each phase runs once.

    The phases of CHAINED share one fixture directory and run in that order: each one opens what the phases before
    it stored. Asked for a later phase, run() first runs the earlier ones that have not run; when one of them failed,
    the later phase does not run and fails with a message that names the failed one. journal-order makes its own
    fresh storage and depends on no other phase.
    """

    def __init__(self, binary, directory, codec):
        self.binary, self.directory, self.codec = binary, private_directory(directory), codec
        self.sources, self.binary_sha256 = source_binding(), sha256(binary)
        self.receipt = {
            "sources": self.sources,
            "binary_sha256": self.binary_sha256,
            "source_commit": subprocess.check_output(["git", "-C", str(REPO), "rev-parse", "HEAD"], text=True,
                                                     timeout=60).strip(),
            "phases": [],
            "scope": "real five-tier storage, contexts bridge, native handlers/dispatcher and bounded delivery "
                     "components; no external HTTP or live Cloud connection",
        }
        self.passed = {}  # phase: whether it passed; a phase is here once it started
        self.root = None

    def run(self, phase):
        """Run `phase` after the earlier phases it needs; raise RuntimeError when it or one of them fails."""
        earlier = CHAINED[:CHAINED.index(phase)] if phase in CHAINED else ()
        for before in earlier:
            if before not in self.passed:
                try:
                    self._phase(before)
                except Exception as error:
                    raise RuntimeError(f"{self.codec}/{phase} did not run: the {before} phase it needs ran first "
                                       f"and failed") from error
            if not self.passed[before]:
                raise RuntimeError(f"{self.codec}/{phase} did not run: the {before} phase it needs failed "
                                   f"(test_storage[{self.codec}-{before}])")
        if phase in self.passed:
            raise RuntimeError(f"{self.codec}/{phase} already ran in this session")
        self._phase(phase)

    def _phase(self, phase):
        self.passed[phase] = False
        if phase == "journal-order":
            root = make_fixture(self.directory, self.codec + "-journal-order")
        else:
            if self.root is None:
                self.root = make_fixture(self.directory, self.codec)
            root = self.root
        result, rows = self._execute(root, phase)
        if source_binding() != self.sources or sha256(self.binary) != self.binary_sha256:
            raise RuntimeError("source or binary changed during the run")
        if phase == "census":
            if result:
                raise RuntimeError(f"{self.codec}/{phase} failed; retained logs in {root}")
            check_census(rows, self.codec)
        elif phase == "journal-order":
            check_journal_order(rows, result, self.codec, root)
        else:
            check_rows(rows, result, self.codec, phase, root)
        self.passed[phase] = True

    def _execute(self, root, phase):
        environment = os.environ.copy()
        environment.update(PROMQL_FIXTURE_ROOT=str(root),
                           PROMQL_STORAGE_FIXTURE_PHASE=phase, PROMQL_STORAGE_FIXTURE_CODEC=self.codec)
        command = [str(self.binary), "-c", "config/netdata.conf", "-W", "promql-dbengine-storage"]
        print(f"{root.name}/{phase}: {shlex.join(command)}", flush=True)
        start = time.monotonic()
        census_input = None
        if phase == "census":
            census_input = "".join(
                f"{uuid} {tier} {first} {last}\n" for uuid, tier, first, last in CENSUS_REQUESTS
            ).encode()
            (root / "census.stdin").write_bytes(census_input)
        with (root / f"{phase}.stdout").open("wb") as stdout, (root / f"{phase}.stderr").open("wb") as stderr:
            process = subprocess.Popen(command, cwd=root, env=environment, stdout=stdout, stderr=stderr,
                                       stdin=subprocess.PIPE if census_input else None)
            (root / f"{phase}.process.json").write_text(
                json.dumps({"pid": process.pid, "command": command, "binary_sha256": self.binary_sha256}, indent=2)
                + "\n"
            )
            try:
                process.communicate(input=census_input, timeout=PHASE_SECONDS)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
                raise RuntimeError(f"{self.codec}/{phase} did not finish in {PHASE_SECONDS} seconds and was "
                                   f"stopped; retained logs in {root}") from None
            except BaseException:
                # An interrupt: end and reap this exact child before the run removes its directory.
                process.kill()
                process.wait()
                raise
            result = process.returncode
        rows = [json.loads(line) for line in (root / f"{phase}.stdout").read_text().splitlines()
                if line.startswith("{")]
        self.receipt["phases"].append({
            "codec": self.codec, "phase": phase, "exit": result, "seconds": time.monotonic() - start,
            "records": rows, "stdout_sha256": sha256(root / f"{phase}.stdout"),
            "stderr_sha256": sha256(root / f"{phase}.stderr")})
        (self.directory / "receipt.json").write_text(json.dumps(self.receipt, indent=2) + "\n")
        return result, rows
