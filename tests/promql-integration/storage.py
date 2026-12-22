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
    "refuse-first-replay",
    "cancel-before-open",
    "refuse-open",
    "refuse-partial-page",
    "refuse-warm-view",
    "cancel-point",
    "cold-success",
    "refuse-cold-routing",
    "refuse-worker-view",
    "cancel-worker-view",
    "private-collision-success",
    "private-refusal-precedes-cancel",
}
COLLECTION_CASES = {(name, tier) for name in [
    "mixed-ordinary", "mixed-counter", "negative-extrema", "partial-gap",
] for tier in range(1, 5)} | {
    ("all-gap-reset", 1), ("after-gap-reset", 1), ("mixed-gauge-start", 0), ("mixed-counter-start", 0),
    ("raw-counter", 0), ("raw-reset", 0), ("raw-new-cadence", 0),
    ("ordinary-backfill", 1), ("coarse-backfill", 2),
}
PROVIDER_CASES = {
    "legacy-start", "anchored-start", "alias-common-basis", "aliases-logical", "empty-grid", "reset",
    "positive-counter", "legacy-negative", "legacy-absolute", "gauge", "reserved-chart-labels", "backed-quantile",
    "average-overlap", "average-overlap-anchor", "average-forward", "rate-overlap", "gauge-off-grid",
    "release-successor-retained", "release-successor-anchor",
    "average-sparse", "average-sparse-overlap", "minimum-sparse-reset", "stale-selector",
    "before-stale", "after-stale", "timestamp-before-stale", "timestamp-after-stale",
    "timestamp-own-range", "ranges-common-basis",
    "last-across-stale", "timestamp-of-last", "present-across-stale", "count-across-stale",
    "present-only-stale", "count-only-stale", "changes-across-stale", "resets-across-stale",
    "gap-prefix", "reset-gap-prefix", "fine-coarse-fine", "fine-coarse-first", "fine-coarse-last",
    "fine-coarse-negative", "fine-coarse-absolute", "fine-coarse-native", "fine-coarse-alias", "fine-coarse-replay",
    "fine-coarse-anchor-window",
}
PROVIDER_CASES |= {f"checkpoint-{mode}-{pages}" for mode in ("native", "legacy")
                   for pages in (16, 17, 33, 129, 513, 2049)}
PROVIDER_CASES |= {"checkpoint-short", "checkpoint-long"}
PROVIDER_CASES |= {"checkpoint-reset-gap", "checkpoint-reset-gap-alias", "checkpoint-negative", "checkpoint-absolute"}
CHECKPOINT_CALLBACK_CASES = {
    "native-fresh-positions",
    "legacy-fresh-positions",
    "alias-basis",
    "two-metrics-one-provider",
    "native-cold-seek",
    "legacy-cold-seek",
    "reset-gap-cold-seek",
    "native-late-open",
    "legacy-late-open",
    "reset-gap-late-open",
    "mixed-late-open",
    "adjacent-fresh-cursors",
    "interleaved-fresh-cursors",
    "recent-legacy",
    "recent-negative",
    "recent-absolute",
    "recent-mixed",
    "recent-reset-gap",
    "recent-cancel-preserves-prefix",
    "recent-partial-native-failure",
    "recent-partial-legacy-failure",
    "release-inside-replayed-window",
    "release-to-adjacent-page",
    "immediate-release-retained",
    "immediate-release-anchors",
}
DISCOVERY_CASES = {"negative", "reversed", "between-seconds", "zero", "positive-wide", "full-clock", "future-wide"}
OUTPUT_CASES = {"scalar", "string-escaping", "vector", "rollback-during-assembly", "float-precision", "dense-20x360",
                "plain-2049", "plain-100000", "gzip-2049", "gzip-100000",
                "final-series-identity", "identity-long-label", "alternating-ids-2049", "alternating-ids-100000"}
# Plain and alternating-ID outputs both exercise the plain socket writer.
NATIVE_CASES = Counter({"plain-360": 1, "plain-2049": 2, "plain-100000": 2, "gzip-2049": 1, "gzip-100000": 1})
METADATA_REF_CASES = {
    "retiring-chart-stored-row",
    "destroyed-chart-outside-retention",
    "context-prefilters",
    "immutable-source-views",
    "archived-cold",
    "archived-hit",
    "names-one-context",
    "names-archived-unloaded",
    "names-first-witness",
    "names-later-tier-witness",
    "names-retention-hole",
    "names-no-retention",
    "empty-units",
    "empty-units-matched-as-absent",
    "empty-units-not-matched-as-present",
}
REQUEST_CASES = {"body-first", "escaped-separators", "embedded-nul", "empty-first", "invalid-field", "semicolon-order",
                 "escaped-semicolon", "non-form-body", "mime-error-first", "mime-duplicate-same",
                 "mime-duplicate-different", "body-error-before-url", "mime-unicode-i", "mime-unicode-k"}
DESCRIPTION_CASES = {"archived-description-unloaded", "description-no-samples", "description-frozen-strings",
                     "description-updated-strings", "description-deleted-metric", "description-deleted-instance",
                     "description-deleted-context", "description-no-dimensions", "description-cancel-after-row"}
DESCRIPTION_KEY_CASES = {f"{kind}-{length}" for kind in ("field", "labels")
                         for length in (0, 31, 8190, 8193, 24577)}
DESCRIPTION_COST_CASES = {"in-memory-duplicates", "distinct-catalogue", "duplicate-catalogue",
                          "duplicate-one", "duplicate-zero"}
DESCRIPTION_COST_CASES |= {name + "-controlled" for name in DESCRIPTION_COST_CASES}
DESCRIPTION_SORT_CASES = {"empty", "single", "sorted-long", "reverse-long", "cancel-initialization",
                          "cancel-comparison", "cancel-emission", "read-failure", "zero-limit-long"}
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
    "interface-version",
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
                     "compact-partial", "view-refusal", "wire-limits"}
ACLK_SOURCE_CASES = {"plain-8193", "plain-1000000", "gzip-1000000", "long-prefix"}
OPERATION_CASES = {
    "socket-close",
    "retired-id-same-fd",
    "caller-deadline-first",
    "uri-deadline-first",
    "cancel-before-activation",
    "watcher-retirement",
    "shutdown-admission",
}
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
API_ROUTE_CASES = API_HANDLER_CASES - {"pooled-release", "interface-version", "stopping"}


def sha256(path):
    value = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            value.update(block)
    return value.hexdigest()


def source_binding():
    sources = sorted((REPO / "src/database/engine").glob("*"))
    sources += sorted((REPO / "src/web/api/promql").glob("*"))
    sources += sorted((REPO / "src/database/contexts").glob("*"))
    library = REPO / "src/crates/promql-engine"
    sources += sorted((library / "src").rglob("*.rs"))
    sources += [library / "Cargo.toml", library.parent / "Cargo.toml", library.parent / "Cargo.lock",
                library / "include/netdata-promql.h"]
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
            "src/libnetdata/storage-point.h",
            "src/libnetdata/storage_number/storage_number.c",
            "src/libnetdata/storage_number/storage_number.h",
            "src/libnetdata/aral/aral.c",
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
    return {str(path.relative_to(REPO)): sha256(path) for path in sources
            if path.is_file() and path.suffix in {".c", ".h", ".cc", ".cmake", ".py", ".rs", ".toml", ".lock"}}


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


def check_journal_order(rows, result, codec, root):
    cases = [row for row in rows if "journal_order_case" in row]
    page_cases = [row for row in rows if "journal_page_case" in row]
    if (result or len(rows) != 5 or len(cases) != 3 or len(page_cases) != 1
            or page_cases[0]["journal_page_case"] != "selection-expiry" or page_cases[0]["checks"] != 12
            or {row["journal_order_case"] for row in cases} != {"unchecked", "checked", "demand"}
            or any(row["errors"] for row in rows)
            or any(row.get("found", 1) != 1 for row in cases)):
        raise RuntimeError(f"{codec}/journal-order failed; retained logs in {root}")


def check_rows(rows, result, codec, phase, root):
    """The closed set of cases of the write, read and append phases."""
    # Twenty metrics share their extents: the look-ahead of one disk read caches pages for the others. With two metrics
    # whose second pages collide with a cached page, each second page needs its own disk read after the shared first.
    peers = [(row["extent_peers"], row["collisions"], row["pages"], row["errors"]) for row in rows if "extent_peers" in row]
    reads = [row["disk_reads"] for row in rows if "extent_peers" in row]
    expected_peers = [(20, False, 40, 0), (2, True, 4, 0)] if phase == "read" else []
    if peers != expected_peers or (reads and (not 1 <= reads[0] <= 4 or reads[1] != 3)):
        raise RuntimeError(f"{codec}/{phase}: the shared extent read differs: {peers}, disk reads {reads}")
    geometry = [row for row in rows if "storage_geometry" in row]
    prefix_rows = [row for row in rows if "prefix_cost" in row]
    expected_prefix = {(name, repeat) for name in ("cost_native", "cost_legacy", "cost_gauge")
                       for repeat in range(6)} if phase == "read" else set()
    if ({(row["prefix_cost"], row["repeat"]) for row in prefix_rows} != expected_prefix
            or len(prefix_rows) != len(expected_prefix)):
        raise RuntimeError("moving counter window fixture roster differs")
    expected_geometry = {"singleton-intervals"} if phase == "read" else set()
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
    faults = [row for row in rows if "storage_fault" in row]
    collections = [row for row in rows if "collection_case" in row]
    providers = [row for row in rows if "provider_case" in row]
    checkpoint_memory = [row for row in rows if "checkpoint_memory" in row]
    checkpoint_callbacks = [row for row in rows if "checkpoint_callback" in row]
    discoveries = [row for row in rows if "discovery_case" in row]
    outputs = [row for row in rows if "output_case" in row]
    natives = [row for row in rows if "native_case" in row]
    metadata_refs = [row for row in rows if "metadata_ref_case" in row]
    descriptions = [row for row in rows if "metadata_description_case" in row]
    description_sorts = [row for row in rows if "metadata_sort_case" in row]
    description_costs = [row for row in rows if "metadata_cost_case" in row]
    description_keys = [row for row in rows if "metadata_key_case" in row]
    requests = [row for row in rows if "request_case" in row]
    api_handlers = [row for row in rows if "api_handler_case" in row]
    mqtt_sources = [row for row in rows if "mqtt_source_case" in row]
    aclk_sources = [row for row in rows if "aclk_source_case" in row]
    operations = [row for row in rows if "operation_case" in row]
    api_routes = [row for row in rows if "api_route_case" in row]
    expected_faults = FAULT_CASES if phase == "read" else set()
    expected_collections = COLLECTION_CASES if phase == "read" else set()
    expected_providers = PROVIDER_CASES if phase == "read" else set()
    expected_checkpoints = {"native", "legacy"} if phase == "read" else set()
    expected_checkpoint_callbacks = CHECKPOINT_CALLBACK_CASES if phase == "read" else set()
    expected_discoveries = DISCOVERY_CASES if phase == "read" else set()
    expected_outputs = OUTPUT_CASES if phase == "read" else set()
    expected_natives = NATIVE_CASES if phase == "read" else Counter()
    expected_readers = {"shared", "private"} if phase == "read" else set()
    retained_workspace = [row for row in rows if "retained_page_workspace" in row]
    shared_readers = [row for row in rows if "same_page_readers" in row]
    expected_refs = METADATA_REF_CASES if phase == "read" else set()
    expected_descriptions = DESCRIPTION_CASES if phase == "read" else set()
    expected_description_sorts = DESCRIPTION_SORT_CASES if phase == "read" else set()
    expected_description_costs = DESCRIPTION_COST_CASES if phase == "read" else set()
    expected_description_keys = DESCRIPTION_KEY_CASES if phase == "read" else set()
    expected_requests = REQUEST_CASES if phase == "read" else set()
    expected_api = API_HANDLER_CASES if phase == "read" else set()
    expected_mqtt = MQTT_SOURCE_CASES if phase == "read" else set()
    expected_aclk = ACLK_SOURCE_CASES if phase == "read" else set()
    expected_operations = OPERATION_CASES if phase == "read" else set()
    expected_routes = API_ROUTE_CASES if phase == "read" else set()
    if (
        result
        or len(rows)
        != 36
        + len(expected_peers)
        + len(expected_windows)
        + len(expected_anchors)
        + len(expected_overlap)
        + len(expected_prefix)
        + len(expected_geometry)
        + len(expected_singletons)
        + len(expected_faults)
        + len(expected_collections)
        + len(expected_providers)
        + len(expected_checkpoints)
        + len(expected_checkpoint_callbacks)
        + len(expected_discoveries)
        + len(expected_outputs)
        + sum(expected_natives.values())
        + len(expected_readers)
        + int(phase == "read")
        + len(expected_refs)
        + len(expected_descriptions)
        + len(expected_description_sorts)
        + len(expected_description_costs)
        + len(expected_description_keys)
        + len(expected_requests)
        + len(expected_api)
        + len(expected_mqtt)
        + len(expected_aclk)
        + len(expected_operations)
        + len(expected_routes)
        or {row["storage_geometry"] for row in geometry} != expected_geometry
        or any(row["errors"] for row in rows)
        or {(row["storage_singleton"], row["tier"]) for row in singletons} != expected_singletons
        or {row["storage_fault"] for row in faults} != expected_faults
        or {(row["collection_case"], row["tier"]) for row in collections} != expected_collections
        or {row["provider_case"] for row in providers} != expected_providers
        or {row["checkpoint_memory"] for row in checkpoint_memory} != expected_checkpoints
        or {row["checkpoint_callback"] for row in checkpoint_callbacks} != expected_checkpoint_callbacks
        or {row["discovery_case"] for row in discoveries} != expected_discoveries
        or {row["output_case"] for row in outputs} != expected_outputs
        or Counter(row["native_case"] for row in natives) != expected_natives
        or len(retained_workspace) != int(phase == "read")
        or any(row["retained_page_workspace"] is not True for row in retained_workspace)
        or {row["same_page_readers"] for row in shared_readers} != expected_readers
        or any(row["after_close"] for row in shared_readers)
        or any(not row["short_write"] or row["bytes"] != row["received"] for row in natives)
        or {row["metadata_ref_case"] for row in metadata_refs} != expected_refs
        or {row["metadata_description_case"] for row in descriptions} != expected_descriptions
        or {row["metadata_sort_case"] for row in description_sorts} != expected_description_sorts
        or {row["metadata_cost_case"] for row in description_costs} != expected_description_costs
        or {row["metadata_key_case"] for row in description_keys} != expected_description_keys
        or any(row["rows"] and not row["pointer_checks"] for row in descriptions)
        or {row["request_case"] for row in requests} != expected_requests
        or {row["api_handler_case"] for row in api_handlers} != expected_api
        or {row["mqtt_source_case"] for row in mqtt_sources} != expected_mqtt
        or {row["aclk_source_case"] for row in aclk_sources} != expected_aclk
        or {row["operation_case"] for row in operations} != expected_operations
        or {row["api_route_case"] for row in api_routes} != expected_routes
        or any(row["releases"] != 1 for row in mqtt_sources)
        or any(
            (row["rows"] and not row["pointer_checks"])
            or row["remaining_provider"]
            or row["remaining_views"]
            for row in metadata_refs
        )
        or any(row["remaining_handles"] for row in faults)
    ):
        raise RuntimeError(f"{codec}/{phase} failed; retained logs in {root}")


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
