// SPDX-License-Identifier: GPL-3.0-or-later

#include "provider-internal.h"
#include "database/rrd.h"
#include "database/rrddim-collection.h"
#include "aclk/mqtt_websockets/mqtt_ng.h"

#define PROVIDER_BASE ((time_t)1700002800)

int promql_output_fixture(netdata_promql_engine_t *engine);
int promql_request_fixture(netdata_promql_engine_t *engine);
int promql_api_fixture(void);
#ifdef NETDATA_INTERNAL_CHECKS
int promql_description_sort_fixture(netdata_promql_engine_t *engine);
#endif
int promql_aclk_source_fixture(netdata_promql_engine_t *engine);
int promql_operations_fixture(netdata_promql_engine_t *engine);
int promql_metadata_reference_fixture(netdata_promql_engine_t *engine, RRDSET *chart, RRDDIM *dimension);

typedef struct {
    const char *name, *expression;
    unsigned when, lookback;
    bool absolute;
    double value;
    uint64_t series;
    uint32_t status;
} PROVIDER_CASE;

typedef struct {
    netdata_promql_provider_t table;
    uint64_t releases, windows, replay_points;
    int64_t from_ms;
    bool below_bound, checked_interior, probe_successor, replayed_successor, invalid_point;
} PROVIDER_CURSOR_TRACE;

static PROVIDER_CURSOR_TRACE *provider_cursor_trace;

static bool projected_float(const netdata_promql_point_t *point) {
    return point->sample.value.kind == NETDATA_PROMQL_VALUE_FLOAT &&
           !point->sample.start_time_ms && !point->sample.value.reserved &&
           !point->rollup_interval_s && !point->reserved;
}

static uint32_t provider_trace_next(void *context, void *handle, int64_t until_ms,
                                    const netdata_promql_callback_control_t *control,
                                    netdata_promql_point_t *point, netdata_promql_bytes_t *error) {
    PROVIDER_CURSOR_TRACE *trace = provider_cursor_trace;
    // The Rust adapter zero-initializes the record. Check the provider independently.
    memset(point, 0x5a, sizeof(*point));
    uint32_t status = trace->table.cursor_next(context, handle, until_ms, control, point, error);
    if(status == NETDATA_PROMQL_OK && !projected_float(point)) trace->invalid_point = true;
    // Seconds 1-5 share a page. At the exact first output tick the copied fourth float
    // must already be outside the window, even if the caller never asks for a successor.
    int64_t fourth = (int64_t)(PROVIDER_BASE + 4) * 1000;
    if(status == NETDATA_PROMQL_OK && point->sample.time_ms == fourth && until_ms == fourth) {
        netdata_promql_bytes_t discarded = {0};
        trace->checked_interior = true;
        if(trace->table.cursor_window(context, handle, fourth, control, &discarded) != NETDATA_PROMQL_PROVIDER_ERROR)
            trace->below_bound = true;
        if(trace->probe_successor) {
            // At 4s + 1ms the window is empty. Asking for a replay must not consume the fifth slot.
            netdata_promql_point_t empty;
            if(trace->table.cursor_window(context, handle, fourth + 1, control, error) != NETDATA_PROMQL_OK ||
               trace->table.cursor_window_next(context, handle, fourth + 1000, control, &empty, error) != NETDATA_PROMQL_END)
                trace->below_bound = true;
        }
    }
    // The fifth slot ends the page. It must still be readable from the
    // checkpoint saved by the preceding in-callback release at 4s + 1ms.
    if(trace->probe_successor && status == NETDATA_PROMQL_OK && point->sample.time_ms == fourth + 1000) {
        netdata_promql_point_t replay;
        memset(&replay, 0x5a, sizeof(replay));
        trace->replayed_successor =
            trace->checked_interior &&
            trace->table.cursor_window(context, handle, fourth + 1, control, error) == NETDATA_PROMQL_OK &&
            trace->table.cursor_window_next(context, handle, fourth + 1000, control, &replay, error) == NETDATA_PROMQL_OK &&
            replay.sample.time_ms == fourth + 1000 && projected_float(&replay) &&
            netdata_promql_double_from_bits(replay.sample.value.payload.float_bits) == 5;
    }
    return status;
}

static uint32_t provider_trace_release(void *context, void *handle, int64_t from_ms,
                                       const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROVIDER_CURSOR_TRACE *trace = provider_cursor_trace;
    uint32_t status = trace->table.cursor_release(context, handle, from_ms, control, error);
    if(trace->checked_interior && from_ms == (int64_t)(PROVIDER_BASE + 4) * 1000 + 1)
        trace->below_bound = true;
    trace->releases++;
    if(status == NETDATA_PROMQL_OK && from_ms > trace->from_ms) trace->from_ms = from_ms;
    return status;
}

static uint32_t provider_trace_window(void *context, void *handle, int64_t first_ms,
                                      const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROVIDER_CURSOR_TRACE *trace = provider_cursor_trace;
    uint32_t status = trace->table.cursor_window(context, handle, first_ms, control, error);
    trace->windows++;
    if(status == NETDATA_PROMQL_OK && first_ms < trace->from_ms) trace->below_bound = true;
    return status;
}

static uint32_t provider_trace_window_next(void *context, void *handle, int64_t until_ms,
                                           const netdata_promql_callback_control_t *control,
                                           netdata_promql_point_t *point, netdata_promql_bytes_t *error) {
    PROVIDER_CURSOR_TRACE *trace = provider_cursor_trace;
    uint32_t status = trace->table.cursor_window_next(context, handle, until_ms, control, point, error);
    trace->replay_points += status == NETDATA_PROMQL_OK;
    return status;
}

typedef struct { uint64_t rows; } DISCOVERY_RESULT;

static uint32_t discovery_begin(void *context __maybe_unused, const netdata_promql_output_header_t *header,
                                 const netdata_promql_callback_control_t *control __maybe_unused,
                                 netdata_promql_bytes_t *error __maybe_unused) {
    return header->value_type == NETDATA_PROMQL_TYPE_VECTOR ? NETDATA_PROMQL_OK : NETDATA_PROMQL_OUTPUT_ERROR;
}

static uint32_t discovery_chunk(void *context, const netdata_promql_chunk_t *chunk,
                                 const netdata_promql_callback_control_t *control __maybe_unused,
                                 netdata_promql_bytes_t *error __maybe_unused) {
    if(chunk->kind == NETDATA_PROMQL_CHUNK_ANNOTATIONS) return NETDATA_PROMQL_OK;
    if(chunk->kind != NETDATA_PROMQL_CHUNK_SERIES || chunk->payload.series.points.len) return NETDATA_PROMQL_OUTPUT_ERROR;
    ((DISCOVERY_RESULT *)context)->rows++;
    return NETDATA_PROMQL_OK;
}

static uint32_t discovery_commit(void *context __maybe_unused,
                                  const netdata_promql_query_observations_t *observations __maybe_unused,
                                  const netdata_promql_callback_control_t *control __maybe_unused,
                                  netdata_promql_bytes_t *error __maybe_unused) {
    return NETDATA_PROMQL_OK;
}

static void discovery_abort(void *context __maybe_unused,
                              const netdata_promql_accounting_context_t *account __maybe_unused) {}

static int discovery_case(netdata_promql_engine_t *engine, netdata_promql_selector_t *selector,
                            const char *name, netdata_promql_bounds_t bounds, uint64_t expected) {
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid};
    netdata_promql_provider_t provider = promql_provider(&context);
    DISCOVERY_RESULT result = {0};
    netdata_promql_output_t output = {.header = {NETDATA_PROMQL_ABI_VERSION, sizeof(output)}, .context = &result,
        .begin = discovery_begin, .chunk = discovery_chunk, .commit = discovery_commit, .abort = discovery_abort};
    netdata_promql_report_t *report = NULL;
    const netdata_promql_selector_t *selectors[] = {selector};
    uint32_t status = netdata_promql_discover(engine, &provider, bounds, selectors, 1, NULL, &output, &report);
    netdata_promql_query_observations_t observations = {0};
    if(report) netdata_promql_report_observations(report, &observations);
    uint64_t reads = 0;
    for(size_t i = 0; i < RRD_STORAGE_TIERS; i++) reads += context.storage_points[i] + context.storage_pages[i];
    int errors = status != NETDATA_PROMQL_OK || result.rows != expected || reads ||
        context.reconstruction_points || observations.samples_fetched;
    if(errors) fprintf(stderr, "discovery mismatch: %s status%u rows%"PRIu64" expected%"PRIu64" reads%"PRIu64"\n",
                        name, status, result.rows, expected, reads);
    if(report) netdata_promql_report_release(report);
    printf("{\"discovery_case\":\"%s\",\"status\":%u,\"rows\":%"PRIu64",\"errors\":%d}\n",
           name, status, result.rows, errors);
    return errors;
}

static int provider_case(netdata_promql_engine_t *engine, const PROVIDER_CASE *test,
                         netdata_promql_query_observations_t *observed) {
    bool anchor_probe = !strcmp(test->name, "release-successor-anchor");
    bool probe_successor = anchor_probe || !strcmp(test->name, "release-successor-retained");
    bool anchor_average = anchor_probe || !strcmp(test->name, "average-overlap-anchor");
    bool sparse = !strcmp(test->name, "average-sparse");
    bool sparse_overlap = !strcmp(test->name, "average-sparse-overlap");
    bool sparse_counter = !strcmp(test->name, "minimum-sparse-reset");
    bool check_interior = anchor_average || probe_successor || !strcmp(test->name, "average-overlap");
    bool overlap = check_interior || !strcmp(test->name, "rate-overlap") || sparse_overlap || sparse_counter;
    bool moving = sparse || overlap;
    bool forward_window = moving || !strcmp(test->name, "average-forward");
    PROMQL_SELECTION_STATS stats = {0};
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
        .absolute = test->absolute,
        .anchor_pins = anchor_average || sparse_overlap || !strcmp(test->name, "fine-coarse-anchor-window"),
        .selection_stats = forward_window ? &stats : NULL};
    netdata_promql_provider_t provider = promql_provider(&context);
    PROVIDER_CURSOR_TRACE trace = {.from_ms = INT64_MIN, .probe_successor = probe_successor};
    bool tracing = check_interior || !strcmp(test->name, "checkpoint-long");
    if(tracing) {
        trace.table = provider;
        provider_cursor_trace = &trace;
        if(check_interior) provider.cursor_next = provider_trace_next;
        provider.cursor_release = provider_trace_release;
        provider.cursor_window = provider_trace_window;
        provider.cursor_window_next = provider_trace_window_next;
    }
    netdata_promql_query_t *query = NULL;
    netdata_promql_report_t *report = NULL;
    netdata_promql_result_t *result = NULL;
    uint32_t status = netdata_promql_compile(engine, promql_bytes(test->expression), NULL, &query, &report);
    if(report) { netdata_promql_report_release(report); report = NULL; }
    netdata_promql_precise_request_t request = {
        .header = {NETDATA_PROMQL_ABI_VERSION, sizeof(request)}, .kind = NETDATA_PROMQL_REQUEST_INSTANT,
        .start = {.unix_seconds = PROVIDER_BASE + test->when}, .lookback_ns = (int64_t)test->lookback * INT64_C(1000000000),
    };
    unsigned step = sparse ? 4 : 1;
    if(moving) {
        request.kind = NETDATA_PROMQL_REQUEST_RANGE;
        request.end = request.start;
        request.start.unix_seconds -= step;
        request.interval_ns = step * INT64_C(1000000000);
    }
    if(status == NETDATA_PROMQL_OK)
        status = netdata_promql_collect_precise(query, &provider, &request, NULL, &result, &report);
    provider_cursor_trace = NULL;
    int errors = status != test->status;
    if(tracing) errors += trace.below_bound || trace.invalid_point;
    if(check_interior) errors += !trace.checked_interior;
    if(probe_successor) errors += !trace.replayed_successor;
    if(check_interior || sparse || sparse_overlap)
        errors += context.reconstruction_points != 0;
    netdata_promql_query_observations_t observations = {0};
    if(report) netdata_promql_report_observations(report, &observations);
    if(!strcmp(test->name, "gauge-off-grid")) {
        // Reset delivers 10 once, then the instant matrix reborrows it before 15, 20, 25.
        errors += observations.samples_fetched != 5 || context.storage_points[0] != 4 ||
            observations.statistics.samples.total_queryable_samples != 4;
    }
    if(sparse || sparse_overlap || sparse_counter) {
        // Gauge seconds 6-8 are empty. The disjoint ticks read 1-8, the overlapping ticks 5-9.
        // Only the marker at the exact endpoint 8 crosses the cursor. Counter second 2 resets
        // in a hole, so the two minima of [50, _, 2, 4] and [_, 2, 4, 6] must both be 2.
        errors += context.storage_points[0] != (sparse ? 8 : 5) ||
            observations.samples_fetched != (sparse ? 6 : sparse_overlap ? 3 : 4) ||
            observations.statistics.samples.total_queryable_samples != (sparse ? 5 : sparse_overlap ? 2 : 6) ||
            stats.replay_points != 0;
    }
    else if(forward_window) {
        // The instant scan reborrows one primed point from (0s, 4s].
        // Moving ticks 4 and 5 each admit four positions from seconds 1–5.
        // Only the explicit successor probe replays a slot on the moving path.
        uint64_t replay_positions = overlap ? (uint64_t)probe_successor : 1;
        errors += context.storage_points[0] != (overlap ? 5 : 4) ||
            observations.samples_fetched != 5 ||
            observations.statistics.samples.total_queryable_samples != (overlap ? 8 : 4) ||
            stats.replay_points != replay_positions;
        if(stats.replay_points != replay_positions)
            fprintf(stderr, "%s decoded %"PRIu64" replay positions, expected %"PRIu64"\n",
                    test->name, stats.replay_points, replay_positions);
    }
    if(observed) *observed = observations;
    if(status == NETDATA_PROMQL_OK) {
        netdata_promql_result_info_t info = {0};
        errors += netdata_promql_result_info(result, &info) != NETDATA_PROMQL_OK;
        errors += info.series_count != test->series;
        if(test->series && info.series_count) {
            if(forward_window) {
                netdata_promql_series_info_t series = {0};
                errors += netdata_promql_result_series_info(result, 0, &series) != NETDATA_PROMQL_OK ||
                    series.point_count != (moving ? 2 : 1);
            }
            netdata_promql_point_info_t point = {0};
            errors += netdata_promql_result_point(result, 0, moving ? 1 : 0, &point) != NETDATA_PROMQL_OK;
            errors += point.value_kind != NETDATA_PROMQL_VALUE_FLOAT ||
                netdata_promql_double_from_bits(point.value_bits) != test->value ||
                point.time_ms != (int64_t)(PROVIDER_BASE + test->when) * 1000;
            if(moving)
                errors += netdata_promql_result_point(result, 0, 0, &point) != NETDATA_PROMQL_OK ||
                    point.value_kind != NETDATA_PROMQL_VALUE_FLOAT ||
                    netdata_promql_double_from_bits(point.value_bits) != test->value ||
                    point.time_ms != (int64_t)(PROVIDER_BASE + test->when - step) * 1000;
            if(errors) fprintf(stderr, "provider value: %s got %.17g expected %.17g\n", test->name,
                                netdata_promql_double_from_bits(point.value_bits), test->value);
        }
    }
    if(errors && report) {
        netdata_promql_error_t failure;
        if(netdata_promql_report_error(report, 0, &failure) == NETDATA_PROMQL_OK)
            fprintf(stderr, "provider failure: %s status%u %.*s\n", test->name, status,
                    (int)failure.message.len, (const char *)failure.message.data);
    }
    if(result) netdata_promql_result_release(result);
    if(query) netdata_promql_query_release(query);
    if(report) netdata_promql_report_release(report);
    netdata_promql_engine_observations_t remaining = {0};
    errors += netdata_promql_engine_observations(engine, &remaining) != NETDATA_PROMQL_OK;
    errors += remaining.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current != 0;
    if(forward_window) errors += remaining.memory[NETDATA_PROMQL_MEMORY_WORKSPACE].current != 0;
    printf("{\"provider_case\":\"%s\",\"status\":%u,\"errors\":%d"
           ",\"logical_samples\":%"PRIu64",\"cursor_points\":%"PRIu64",\"provider_folds\":%"PRIu64
           ",\"provider_peak\":%"PRIu64",\"remaining_provider\":%"PRIu64
           ",\"cursor_releases\":%"PRIu64",\"cursor_windows\":%"PRIu64",\"cursor_replay_points\":%"PRIu64
           ",\"released_from_ms\":%"PRIi64",\"below_bound\":%s}\n",
           test->name, status, errors, observations.samples_fetched,
           context.storage_points[0], context.reconstruction_points,
           observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].peak,
           remaining.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current,
           trace.releases, trace.windows, trace.replay_points, trace.from_ms, trace.below_bound ? "true" : "false");
    return errors;
}

typedef struct {
    netdata_promql_engine_t *engine;
    netdata_promql_control_t *control;
    unsigned mode, points;
    int errors;
    bool alias_shared;
    uint32_t next_error;
    unsigned cold_first_samples, cold_target;
    uint64_t storage_points, reconstruction_points, recent_prefix_points;
    RRDENG_READ_LEASE retained_allocation;
} CHECKPOINT_SCENARIO;

static int read_allocation_fixture(netdata_promql_engine_t *engine,
                                   const netdata_promql_accounting_context_t *account,
                                   RRDENG_READ_LEASE *retained) {
    const struct { RRDENG_READ_MEMORY_KIND kind; uint32_t category; } kinds[] = {
        {RRDENG_READ_MEMORY_WORKSPACE, NETDATA_PROMQL_MEMORY_WORKSPACE},
        {RRDENG_READ_MEMORY_PAGE, NETDATA_PROMQL_MEMORY_PROVIDER_HELD},
        {RRDENG_READ_MEMORY_BORROWED, NETDATA_PROMQL_MEMORY_BORROWED_VIEW},
    };
    const uint64_t sizes[] = {0, 257};
    PROMQL_READ_FRAME frame = {.account = account};
    int errors = 0;
    for(size_t kind = 0; kind < sizeof(kinds) / sizeof(kinds[0]); kind++) {
        for(size_t size = 0; size < sizeof(sizes) / sizeof(sizes[0]); size++) {
            int before_errors = errors;
            netdata_promql_engine_observations_t before = {0}, reference = {0}, actual = {0};
            errors += netdata_promql_engine_observations(engine, &before) != NETDATA_PROMQL_OK;
            netdata_promql_allocation_handle_t *direct = NULL;
            if(netdata_promql_allocation_acquire(account, kinds[kind].category, sizes[size], &direct) != NETDATA_PROMQL_OK) {
                errors++;
                continue;
            }
            errors += netdata_promql_engine_observations(engine, &reference) != NETDATA_PROMQL_OK;
            netdata_promql_allocation_release(direct);

            RRDENG_READ_LEASE lease = {0};
            if(!promql_read_acquire(&frame, kinds[kind].kind, sizes[size], &lease)) {
                errors++;
                continue;
            }
            errors += !lease.allocation || !lease.resize || !lease.release;
            errors += netdata_promql_engine_observations(engine, &actual) != NETDATA_PROMQL_OK;
            // The adapter should cost exactly the public handle it owns.
            for(size_t category = 0; category < NETDATA_PROMQL_MEMORY_KINDS; category++)
                errors += actual.memory[category].current != reference.memory[category].current;
            errors += !rrdeng_read_lease_resize(&lease, 1025);
            errors += netdata_promql_engine_observations(engine, &actual) != NETDATA_PROMQL_OK;
            errors += actual.memory[kinds[kind].category].current != before.memory[kinds[kind].category].current + 1025;
            errors += !rrdeng_read_lease_resize(&lease, 0);
            errors += netdata_promql_engine_observations(engine, &actual) != NETDATA_PROMQL_OK;
            errors += actual.memory[kinds[kind].category].current != before.memory[kinds[kind].category].current;
            rrdeng_read_lease_release(&lease);
            rrdeng_read_lease_release(&lease);
            errors += lease.allocation != NULL || lease.resize != NULL || lease.release != NULL;
            errors += netdata_promql_engine_observations(engine, &actual) != NETDATA_PROMQL_OK;
            for(size_t category = 0; category < NETDATA_PROMQL_MEMORY_KINDS; category++)
                errors += actual.memory[category].current != before.memory[category].current;
            if(errors != before_errors)
                fprintf(stderr, "read allocation mismatch: kind%u bytes%"PRIu64" errors%d\n",
                        (unsigned)kinds[kind].kind, sizes[size], errors - before_errors);
        }
    }
    RRDENG_READ_LEASE refused = {.allocation = &frame, .resize = promql_read_resize, .release = promql_read_release};
    errors += promql_read_acquire(&frame, (RRDENG_READ_MEMORY_KIND)99, 1, &refused);
    errors += refused.allocation != NULL || refused.resize != NULL || refused.release != NULL;
    PROMQL_READ_FRAME missing = {0};
    refused = (RRDENG_READ_LEASE){.allocation = &frame, .resize = promql_read_resize, .release = promql_read_release};
    errors += promql_read_acquire(&missing, RRDENG_READ_MEMORY_WORKSPACE, 1, &refused);
    errors += refused.allocation != NULL || refused.resize != NULL || refused.release != NULL;
    errors += !promql_read_acquire(&frame, RRDENG_READ_MEMORY_BORROWED, 64, retained);
    return errors;
}

static bool checkpoint_series(netdata_promql_provider_t *provider, void *query, const char *dimension,
                               bool alias, netdata_promql_bounds_t bounds,
                               const netdata_promql_callback_control_t *control, netdata_promql_series_open_t *out) {
    netdata_promql_matcher_t matchers[] = {
        {.kind = NETDATA_PROMQL_MATCH_EQUAL, .name = promql_bytes("netdata_context"),
         .value = promql_bytes("fixture.checkpoints")},
        {.kind = NETDATA_PROMQL_MATCH_EQUAL, .name = promql_bytes("netdata_dimension_id"),
         .value = promql_bytes(dimension)},
    };
    netdata_promql_selection_request_t request = {.bounds = bounds, .matchers = {matchers, 2}};
    void *selection = NULL;
    netdata_promql_bytes_t error = {0};
    const netdata_promql_accounting_context_t *account = NULL;
    if(netdata_promql_callback_accounting(control, &account) != NETDATA_PROMQL_OK ||
       provider->selection_open(provider->context, query, &request, control, &selection, &error) != NETDATA_PROMQL_OK)
        return false;
    bool found = false;
    for(;;) {
        netdata_promql_series_open_t series = {0};
        netdata_promql_provider_diagnostics_t diagnostics;
        uint32_t status = provider->selection_next(provider->context, selection, control, &series, &diagnostics, &error);
        if(status != NETDATA_PROMQL_OK) break;
        bool name_matches = false, dimension_matches = false;
        for(uint64_t i = 0; i < series.labels.len; i++) {
            netdata_promql_label_t label = series.labels.data[i];
            if(!promql_label_compare(label.name, promql_bytes("__name__")))
                name_matches = !promql_label_compare(label.value, promql_bytes(alias ? "fixture.checkpoints" : "fixture_checkpoints"));
            if(!promql_label_compare(label.name, promql_bytes("netdata_dimension_id")))
                dimension_matches = !promql_label_compare(label.value, promql_bytes(dimension));
        }
        if(name_matches && dimension_matches) { *out = series; found = true; break; }
        provider->series_close(provider->context, series.handle, account);
    }
    provider->selection_close(provider->context, selection, account);
    return found;
}

#define CHECKPOINT_READ_MAX 1024

// Read consecutive bounded points until the cursor proves interior-empty or terminal.
static unsigned checkpoint_forward(netdata_promql_provider_t *provider, void *handle, int64_t until_ms,
                                   const netdata_promql_callback_control_t *control,
                                   netdata_promql_sample_t *samples, unsigned limit,
                                   uint32_t *status, netdata_promql_bytes_t *error) {
    unsigned count = 0;
    *status = NETDATA_PROMQL_OK;
    while(count < limit) {
        netdata_promql_point_t point;
        uint32_t result = provider->cursor_next(provider->context, handle, until_ms, control, &point, error);
        if(result == NETDATA_PROMQL_BEFORE_NEXT || result == NETDATA_PROMQL_END) break;
        if(result != NETDATA_PROMQL_OK) { *status = result; break; }
        samples[count++] = point.sample;
    }
    return count;
}

static int checkpoint_read_all(netdata_promql_provider_t *provider, void *cursor, unsigned points,
                               const netdata_promql_callback_control_t *control, int64_t until_ms) {
    unsigned read = 0;
    netdata_promql_bytes_t error = {0};
    for(;;) {
        netdata_promql_point_t point;
        uint32_t status = provider->cursor_next(provider->context, cursor, until_ms, control, &point, &error);
        if(status == NETDATA_PROMQL_END) return read != points;
        if(status != NETDATA_PROMQL_OK) return 1;
        read++;
        if(point.sample.time_ms != (int64_t)(PROVIDER_BASE + read) * 1000 ||
           point.sample.value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
           point.sample.value.payload.float_bits != netdata_promql_double_bits(2.0 * read)) return 1;
    }
}

static int checkpoint_recent_points(const netdata_promql_sample_t *samples, unsigned count,
                                    unsigned target, bool negative, bool reset_gap) {
    int errors = 0;
    for(unsigned index = 0; index < count; index++) {
        unsigned tick = target + index;
        double value = 2.0 * tick;
        if(reset_gap && tick >= 73) value = 2.0 * (tick - 73);
        else if(reset_gap && tick >= 69) value = 2.0 * (tick - 68);
        if(negative) value = -value;
        uint64_t bits = reset_gap && tick == 73 ? UINT64_C(0x7ff0000000000002) : netdata_promql_double_bits(value);
        const netdata_promql_sample_t *point = &samples[index];
        errors += point->time_ms != (int64_t)(PROVIDER_BASE + tick) * 1000 ||
            point->value.kind != NETDATA_PROMQL_VALUE_FLOAT || point->value.payload.float_bits != bits;
    }
    return errors;
}

static int checkpoint_verify_points(netdata_promql_provider_t *provider, void *cursor, netdata_promql_next_callback_t next,
                                    unsigned first, unsigned last, const netdata_promql_callback_control_t *control,
                                    netdata_promql_bytes_t *error) {
    int64_t until = (int64_t)(PROVIDER_BASE + last) * 1000;
    for(unsigned tick = first; tick <= last; tick++) {
        netdata_promql_point_t point;
        if(next(provider->context, cursor, until, control, &point, error) != NETDATA_PROMQL_OK ||
           checkpoint_recent_points(&point.sample, 1, tick, false, false))
            return 1;
    }
    return 0;
}

static int checkpoint_release_after_replay(netdata_promql_provider_t *provider, void *cursor, bool adjacent,
                                           const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    const int64_t base = (int64_t)PROVIDER_BASE * 1000;
    const unsigned from = adjacent ? 7 : 3;
    const unsigned end = adjacent ? 12 : 6;
    netdata_promql_point_t point;
    // Each four-point page contributes increments of two. Tick k therefore has counter value 2*k.
    if(checkpoint_verify_points(provider, cursor, provider->cursor_next, 1, 6, control, error) ||
       provider->cursor_window(provider->context, cursor, base + 1000, control, error) != NETDATA_PROMQL_OK ||
       checkpoint_verify_points(provider, cursor, provider->cursor_window_next, 1, 1, control, error))
        return 1;
    // Equal and earlier releases preserve the current replay position and the greatest lower bound.
    if(provider->cursor_release(provider->context, cursor, base + 1000, control, error) != NETDATA_PROMQL_OK ||
       provider->cursor_release(provider->context, cursor, base, control, error) != NETDATA_PROMQL_OK ||
       checkpoint_verify_points(provider, cursor, provider->cursor_window_next, 2, 6, control, error) ||
       provider->cursor_window_next(provider->context, cursor, base + 6000, control, &point, error) != NETDATA_PROMQL_END)
        return 1;
    if(provider->cursor_release(provider->context, cursor, base + 1000 * from, control, error) != NETDATA_PROMQL_OK)
        return 1;
    if(adjacent && checkpoint_verify_points(provider, cursor, provider->cursor_next, from, end, control, error))
        return 1;
    if(provider->cursor_window(provider->context, cursor, base + 1000 * from, control, error) != NETDATA_PROMQL_OK ||
       checkpoint_verify_points(provider, cursor, provider->cursor_window_next, from, end, control, error) ||
       provider->cursor_window_next(provider->context, cursor, base + 1000 * end, control, &point, error) != NETDATA_PROMQL_END)
        return 1;
    return checkpoint_verify_points(provider, cursor, provider->cursor_next, end + 1, end + 1, control, error);
}

static int checkpoint_immediate_release(netdata_promql_provider_t *provider, void *cursor,
                                        netdata_promql_engine_t *engine,
                                        const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    const int64_t base = (int64_t)PROVIDER_BASE * 1000;
    netdata_promql_engine_observations_t before, now;
    if(netdata_promql_engine_observations(engine, &before) != NETDATA_PROMQL_OK) return 1;
    for(unsigned tick = 1; tick <= 4; tick++) {
        int64_t when = base + tick * 1000;
        if(checkpoint_verify_points(provider, cursor, provider->cursor_next, tick, tick, control, error)) return 1;
        if(tick == 3) {
            // After releasing 2s + 1ms, only the third increment is replayable.
            netdata_promql_bytes_t discarded = {0};
            if(provider->cursor_window(provider->context, cursor, when - 1000, control, &discarded) != NETDATA_PROMQL_PROVIDER_ERROR ||
               provider->cursor_window(provider->context, cursor, when - 999, control, error) != NETDATA_PROMQL_OK ||
               checkpoint_verify_points(provider, cursor, provider->cursor_window_next, 3, 3, control, error))
                return 1;
        }
        if(provider->cursor_release(provider->context, cursor, when + 1, control, error) != NETDATA_PROMQL_OK ||
           netdata_promql_engine_observations(engine, &now) != NETDATA_PROMQL_OK)
            return 1;
        // The first page contains four slots. Do not retain it or open its successor at the fourth release.
        uint64_t baseline = before.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current;
        uint64_t pinned = now.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current;
        if(tick < 4 ? pinned <= baseline : pinned != baseline) return 1;
    }
    return checkpoint_verify_points(provider, cursor, provider->cursor_next, 5, 5, control, error);
}

static uint32_t checkpoint_begin(void *handle, const netdata_promql_output_header_t *header __maybe_unused,
                                  const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    CHECKPOINT_SCENARIO *test = handle;
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
                                      .absolute = test->mode == 17,
                                      .anchor_pins = test->mode == 26};
    netdata_promql_provider_t provider = promql_provider(&context);
    netdata_promql_bounds_t bounds = {(int64_t)(PROVIDER_BASE + 1) * 1000,
                                     (int64_t)(PROVIDER_BASE + test->points) * 1000};
    const netdata_promql_accounting_context_t *account = NULL;
    void *query = NULL;
    netdata_promql_series_open_t series = {0}, other = {0};
    netdata_promql_cursor_open_t cursor = {0}, second = {0};
    const char *dimension = test->mode == 1 || test->mode == 7 || test->mode == 10 || test->mode == 15 ? "legacy" :
                            test->mode == 8 || test->mode == 11 || test->mode == 19 ? "reset_gap" :
                            test->mode == 12 || test->mode == 18 ? "mixed" :
                            test->mode == 16 || test->mode == 17 ? "legacy_negative" :
                            test->mode == 21 ? "partial_native" : test->mode == 22 ? "partial_legacy" : "native";
    netdata_promql_bounds_t cursor_bounds = bounds;
    if(test->mode >= 9 && test->mode < 13) {
        test->cold_target = test->points / 2 + 1;
        cursor_bounds.start_ms = (int64_t)(PROVIDER_BASE + test->cold_target) * 1000 - 999;
    }
    if(test->mode == 21 || test->mode == 22) {
        cursor_bounds.start_ms = (int64_t)(PROVIDER_BASE + 20) * 1000;
        cursor_bounds.end_ms = (int64_t)(PROVIDER_BASE + 20) * 1000;
    }
    if(test->mode == 14 || test->mode == 20)
        cursor_bounds.start_ms = (int64_t)(PROVIDER_BASE + 2) * 1000;
    if(netdata_promql_callback_accounting(control, &account) != NETDATA_PROMQL_OK ||
       provider.query_open(provider.context, bounds, control, &query, error) != NETDATA_PROMQL_OK ||
       !checkpoint_series(&provider, query, dimension, false, bounds, control, &series) ||
       provider.cursor_open(provider.context, series.handle, cursor_bounds, control, &cursor, error) != NETDATA_PROMQL_OK) {
        test->errors++; goto finished;
    }
    if(test->mode == 0)
        test->errors += read_allocation_fixture(test->engine, account, &test->retained_allocation);
    if(test->mode == 21 || test->mode == 22) {
        netdata_promql_point_t point;
        if(provider.cursor_release(provider.context, cursor.handle, (int64_t)(PROVIDER_BASE + 20) * 1000,
                                   control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_release(provider.context, cursor.handle, (int64_t)(PROVIDER_BASE + 19) * 1000,
                                   control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_next(provider.context, cursor.handle, cursor_bounds.end_ms, control, &point, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        test->errors += point.sample.time_ms != (int64_t)(PROVIDER_BASE + 20) * 1000 ||
            point.sample.value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
            point.sample.value.payload.float_bits != netdata_promql_double_bits(40);
        test->errors += provider.cursor_next(provider.context, cursor.handle, cursor_bounds.end_ms, control, &point, error) != NETDATA_PROMQL_END;
        if(provider.cursor_open(provider.context, series.handle, bounds, control, &second, error) != NETDATA_PROMQL_OK ||
           provider.cursor_release(provider.context, second.handle, (int64_t)(PROVIDER_BASE + 30) * 1000,
                                   control, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        uint64_t before = context.reconstruction_points;
        uint32_t status = provider.cursor_next(provider.context, second.handle, bounds.end_ms, control, &point, error);
        test->errors += status != NETDATA_PROMQL_OK;
        if(status != NETDATA_PROMQL_OK) goto finished;
        test->errors += point.sample.time_ms != (int64_t)(PROVIDER_BASE + 30) * 1000 ||
            point.sample.value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
            point.sample.value.payload.float_bits != netdata_promql_double_bits(60);
        test->next_error = provider.cursor_next(provider.context, second.handle, bounds.end_ms, control, &point, error);
        test->errors += test->next_error != NETDATA_PROMQL_PROVIDER_ERROR;
        // Native uses its decoded counter anchor; legacy needs one predecessor. Tick 40 adds no fold.
        uint64_t delta = context.reconstruction_points - before;
        test->recent_prefix_points = delta;
        test->errors += delta != (test->mode == 21 ? 1U : 2U);
        test->errors += provider.cursor_next(provider.context, second.handle, bounds.end_ms, control, &point, error) != test->next_error;
        goto finished;
    }
    if(test->mode == 14 || test->mode == 20) {
        netdata_promql_point_t point;
        if(provider.cursor_release(provider.context, cursor.handle, (int64_t)(PROVIDER_BASE + 2) * 1000,
                                   control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_next(provider.context, cursor.handle, bounds.end_ms, control, &point, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        if(test->mode == 20) {
            test->errors += netdata_promql_control_cancel(test->control) != NETDATA_PROMQL_OK;
            // Each native page contains four slots. Cancellation is polled on loading the next page.
            for(unsigned k = 3; k <= 4; k++) {
                test->errors += provider.cursor_release(provider.context, cursor.handle,
                                                       (int64_t)(PROVIDER_BASE + k - 1) * 1000 + 1,
                                                       control, error) != NETDATA_PROMQL_OK;
                uint32_t status = provider.cursor_next(provider.context, cursor.handle, bounds.end_ms, control, &point, error);
                test->errors += status != NETDATA_PROMQL_OK || point.sample.time_ms != (int64_t)(PROVIDER_BASE + k) * 1000 ||
                    point.sample.value.payload.float_bits != netdata_promql_double_bits(2.0 * k);
            }
            // The fourth slot ends the page. A release to the immediate successor
            // drops that page without trying to load the next one.
            test->errors += provider.cursor_release(provider.context, cursor.handle,
                                                   (int64_t)(PROVIDER_BASE + 4) * 1000 + 1,
                                                   control, error) != NETDATA_PROMQL_OK;
            test->next_error = provider.cursor_next(provider.context, cursor.handle, bounds.end_ms, control, &point, error);
            test->errors += test->next_error != NETDATA_PROMQL_CANCELLED;
            test->errors += provider.cursor_next(provider.context, cursor.handle, bounds.end_ms, control, &point, error) != test->next_error;
            goto finished;
        }
        provider.cursor_close(provider.context, cursor.handle, account);
        cursor = (netdata_promql_cursor_open_t){0};
        int64_t when = (int64_t)(PROVIDER_BASE + 3) * 1000;
        netdata_promql_bounds_t restored_bounds = bounds;
        restored_bounds.start_ms = when;
        if(provider.cursor_open(provider.context, series.handle, restored_bounds, control, &cursor, error) != NETDATA_PROMQL_OK ||
           provider.cursor_release(provider.context, cursor.handle, when, control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_open(provider.context, series.handle, restored_bounds, control, &second, error) != NETDATA_PROMQL_OK ||
           provider.cursor_release(provider.context, second.handle, when, control, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        for(unsigned pass = 0; pass < 2; pass++) {
            // The second cursor replaces shared state before the first resumes its restored prefix.
            void *active = pass ? cursor.handle : second.handle;
            netdata_promql_sample_t samples[2];
            uint32_t status = NETDATA_PROMQL_OK;
            unsigned count = checkpoint_forward(&provider, active, bounds.end_ms, control, samples, 2, &status, error);
            if(status != NETDATA_PROMQL_OK) {
                test->errors++; goto finished;
            }
            test->errors += count != 2;
            for(unsigned index = 0; index < count; index++) {
                const netdata_promql_sample_t *sample = &samples[index];
                test->errors += sample->time_ms != when + (int64_t)index * 1000 ||
                    sample->value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                    sample->value.payload.float_bits != netdata_promql_double_bits(6.0 + 2.0 * index);
            }
        }
        test->errors += context.reconstruction_points != 10;
        goto finished;
    }
    if(test->mode == 23 || test->mode == 24) {
        test->errors += checkpoint_release_after_replay(&provider, cursor.handle, test->mode == 24, control, error);
        goto finished;
    }
    if(test->mode == 25 || test->mode == 26) {
        test->errors += checkpoint_immediate_release(&provider, cursor.handle, test->engine, control, error);
        goto finished;
    }
    if(test->mode >= 13 && test->mode <= 19) {
        PROMQL_PHYSICAL *physical = ((PROMQL_SERIES *)series.handle)->physical;
        for(unsigned target = 2; target <= 4; target++) {
            if(target > 2) {
                provider.cursor_close(provider.context, cursor.handle, account);
                cursor = (netdata_promql_cursor_open_t){0};
                if(provider.cursor_open(provider.context, series.handle, bounds, control, &cursor, error) != NETDATA_PROMQL_OK) {
                    test->errors++; goto finished;
                }
            }
            int64_t when = (int64_t)(PROVIDER_BASE + target) * 1000;
            netdata_promql_sample_t samples[CHECKPOINT_READ_MAX];
            uint32_t status = NETDATA_PROMQL_OK;
            if(provider.cursor_release(provider.context, cursor.handle, when, control, error) != NETDATA_PROMQL_OK) {
                test->errors++; goto finished;
            }
            unsigned expected_count = ((target - 1) / 4 + 1) * 4 - target + 1;
            unsigned count = checkpoint_forward(&provider, cursor.handle, bounds.end_ms, control, samples,
                                                expected_count, &status, error);
            if(status != NETDATA_PROMQL_OK || !count) {
                fprintf(stderr, "recent read mode%u status%u count%u\n", test->mode, status, count);
                test->errors++; goto finished;
            }
            int count_errors = count != expected_count;
            int value_errors = checkpoint_recent_points(samples, count, target, test->mode == 16, test->mode == 19);
            if(count_errors || value_errors)
                fprintf(stderr, "recent suffix mode%u target%u count%u expected%u value_errors%d\n",
                        test->mode, target, count, expected_count, value_errors);
            test->errors += count_errors + value_errors;
        }
        test->recent_prefix_points = context.reconstruction_points;
        // Three independent cursors each reconstruct their containing four-point page.
        test->errors += context.reconstruction_points != 12;
        const unsigned ordinary[] = {1, 2, 4, 17, 18, 19, 16};
        const unsigned resets[] = {70, 71, 72, 74, 75, 76, 73, 69, 70};
        const unsigned *targets = test->mode == 19 ? resets : ordinary;
        size_t targets_count = test->mode == 19 ? sizeof(resets) / sizeof(resets[0]) : sizeof(ordinary) / sizeof(ordinary[0]);
        for(size_t i = 0; i < targets_count; i++) {
            provider.cursor_close(provider.context, cursor.handle, account);
            cursor = (netdata_promql_cursor_open_t){0};
            netdata_promql_sample_t samples[CHECKPOINT_READ_MAX];
            uint32_t status = NETDATA_PROMQL_OK;
            uint32_t open_status = provider.cursor_open(provider.context, series.handle, bounds, control, &cursor, error);
            if(open_status != NETDATA_PROMQL_OK) {
                fprintf(stderr, "recent open mode%u target%u status%u\n", test->mode, targets[i], open_status);
                test->errors++; goto finished;
            }
            int64_t when = (int64_t)(PROVIDER_BASE + targets[i]) * 1000;
            uint32_t release_status = provider.cursor_release(provider.context, cursor.handle, when, control, error);
            if(release_status != NETDATA_PROMQL_OK) {
                fprintf(stderr, "recent release mode%u target%u status%u error %.*s\n", test->mode, targets[i],
                        release_status, (int)error->len, (const char *)error->data);
                test->errors++; goto finished;
            }
            bool check_boundary = (test->mode == 19 && targets[i] == 73) || (test->mode != 19 && targets[i] == 17);
            if(check_boundary) {
                netdata_promql_point_t replayed;
                // A release past to leaves the boundary unread, even when it is on a retained page.
                if(provider.cursor_window(provider.context, cursor.handle, when, control, error) != NETDATA_PROMQL_OK ||
                   provider.cursor_window_next(provider.context, cursor.handle, when - 1, control, &replayed, error) != NETDATA_PROMQL_END ||
                   provider.cursor_window_next(provider.context, cursor.handle, when, control, &replayed, error) != NETDATA_PROMQL_END) {
                    test->errors++; goto finished;
                }
            }
            unsigned expected_count = ((targets[i] - 1) / 4 + 1) * 4 - targets[i] + 1;
            unsigned count = checkpoint_forward(&provider, cursor.handle, bounds.end_ms, control, samples,
                                                expected_count, &status, error);
            if(status != NETDATA_PROMQL_OK || !count) {
                fprintf(stderr, "recent read mode%u status%u count%u\n", test->mode, status, count);
                test->errors++; goto finished;
            }
            int count_errors = count != expected_count;
            int value_errors = checkpoint_recent_points(samples, count, targets[i], test->mode == 16, test->mode == 19);
            if(count_errors || value_errors)
                fprintf(stderr, "recent target mode%u target%u count%u expected%u value_errors%d\n",
                        test->mode, targets[i], count, expected_count, value_errors);
            test->errors += count_errors + value_errors;
            if(check_boundary) {
                netdata_promql_point_t replayed;
                if(provider.cursor_window(provider.context, cursor.handle, when, control, error) != NETDATA_PROMQL_OK ||
                   provider.cursor_window_next(provider.context, cursor.handle, when, control, &replayed, error) != NETDATA_PROMQL_OK ||
                   checkpoint_recent_points(&replayed.sample, 1, targets[i], test->mode == 16, test->mode == 19)) {
                    test->errors++; goto finished;
                }
            }
            int basis_errors = !physical->basis_selected || physical->anchored != (test->mode == 13 || test->mode == 19);
            if(basis_errors)
                fprintf(stderr, "recent basis mode%u target%u selected%d anchored%d\n",
                        test->mode, targets[i], physical->basis_selected, physical->anchored);
            test->errors += basis_errors;
        }
        goto finished;
    }
    if(test->mode >= 9) {
        int64_t when = (int64_t)(PROVIDER_BASE + test->cold_target) * 1000;
        double expected = 2.0 * (test->cold_target - (test->mode == 11 ? 73 : 0));
        for(unsigned pass = 0; pass < 2; pass++) {
            netdata_promql_point_t point;
            void *handle = pass ? second.handle : cursor.handle;
            uint32_t status = provider.cursor_next(provider.context, handle, cursor_bounds.end_ms, control, &point, error);
            test->errors += status != NETDATA_PROMQL_OK;
            if(status != NETDATA_PROMQL_OK) goto finished;
            test->errors += point.sample.time_ms != when ||
                point.sample.value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                point.sample.value.payload.float_bits != netdata_promql_double_bits(expected);
            PROMQL_PHYSICAL *physical = ((PROMQL_SERIES *)series.handle)->physical;
            test->errors += !physical->basis_selected || physical->anchored != (test->mode == 9 || test->mode == 11);
            if(pass) break;
            test->cold_first_samples = 1;
            // A later cursor retains the query's origin, including through its metadata alias.
            if(!checkpoint_series(&provider, query, dimension, true, bounds, control, &other)) {
                test->errors++; goto finished;
            }
            test->alias_shared = physical == ((PROMQL_SERIES *)other.handle)->physical;
            test->errors += !test->alias_shared;
            if(provider.cursor_open(provider.context, other.handle, cursor_bounds, control, &second, error) != NETDATA_PROMQL_OK) {
                test->errors++; goto finished;
            }
        }
        goto finished;
    }
    if(test->mode >= 6) {
        netdata_promql_sample_t samples[CHECKPOINT_READ_MAX];
        netdata_promql_point_t point;
        uint32_t status = NETDATA_PROMQL_OK;
        unsigned count = checkpoint_forward(&provider, cursor.handle, cursor_bounds.end_ms, control, samples,
                                            CHECKPOINT_READ_MAX, &status, error);
        if(status != NETDATA_PROMQL_OK || !count) {
            test->errors++; goto finished;
        }
        test->errors += checkpoint_recent_points(samples, count, 1, false, test->mode == 8);
        test->cold_first_samples = count;
        test->cold_target = test->points / 2 + 1;
        int64_t when = (int64_t)(PROVIDER_BASE + test->cold_target) * 1000;
        if(samples[count - 1].time_ms >= when || test->cold_target <= 73) {
            test->errors++; goto finished;
        }
        // The skipped reset/gap prefix must still contribute to the same query basis.
        double expected = 2.0 * (test->cold_target - (test->mode == 8 ? 73 : 0));
        status = provider.cursor_release(provider.context, cursor.handle, when, control, error);
        for(unsigned i = 0; i < 2; i++) {
            if(status == NETDATA_PROMQL_OK)
                status = provider.cursor_next(provider.context, cursor.handle, cursor_bounds.end_ms, control, &point, error);
            test->errors += status != NETDATA_PROMQL_OK;
            if(status == NETDATA_PROMQL_OK)
                test->errors += point.sample.time_ms != when + (int64_t)i * 1000 ||
                    point.sample.value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                    point.sample.value.payload.float_bits != netdata_promql_double_bits(expected + 2.0 * i);
        }
        test->errors += context.reconstruction_points < test->cold_target ||
            context.storage_points[0] < context.reconstruction_points;
        goto finished;
    }
    test->errors += checkpoint_read_all(&provider, cursor.handle, test->points, control, bounds.end_ms);
    if(test->mode == 2 || test->mode == 5) {
        test->errors += !checkpoint_series(&provider, query, test->mode == 5 ? "legacy" : "native",
                                           test->mode == 2, bounds, control, &other);
        if(!other.handle) goto finished;
        test->alias_shared = ((PROMQL_SERIES *)series.handle)->physical == ((PROMQL_SERIES *)other.handle)->physical;
        test->errors += test->alias_shared != (test->mode == 2);
        test->errors += provider.cursor_open(provider.context, other.handle, bounds, control, &second, error) != NETDATA_PROMQL_OK;
        if(second.handle) test->errors += checkpoint_read_all(&provider, second.handle, test->points, control, bounds.end_ms);
    }
    const unsigned targets[] = {1, test->points / 2 + 1, 33, test->points - 3, 17};
    for(size_t i = 0; i < sizeof(targets) / sizeof(targets[0]); i++) {
        provider.cursor_close(provider.context, cursor.handle, account);
        cursor = (netdata_promql_cursor_open_t){0};
        int64_t when = (int64_t)(PROVIDER_BASE + targets[i]) * 1000;
        netdata_promql_bounds_t fresh_bounds = bounds;
        fresh_bounds.start_ms = when;
        netdata_promql_point_t page;
        uint32_t status = provider.cursor_open(provider.context, series.handle, fresh_bounds, control, &cursor, error);
        if(status == NETDATA_PROMQL_OK)
            status = provider.cursor_next(provider.context, cursor.handle, bounds.end_ms, control, &page, error);
        test->errors += status != NETDATA_PROMQL_OK;
        if(status == NETDATA_PROMQL_OK)
            test->errors += page.sample.time_ms != when ||
                page.sample.value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                page.sample.value.payload.float_bits != netdata_promql_double_bits(2.0 * targets[i]);
    }
finished:
    test->storage_points = context.storage_points[0];
    test->reconstruction_points = context.reconstruction_points;
    if(second.handle) provider.cursor_close(provider.context, second.handle, account);
    if(cursor.handle) provider.cursor_close(provider.context, cursor.handle, account);
    if(other.handle) provider.series_close(provider.context, other.handle, account);
    if(series.handle) provider.series_close(provider.context, series.handle, account);
    if(query) provider.query_close(provider.context, query, account);
    if(test->errors) { *error = promql_bytes("counter checkpoint fixture failed"); return NETDATA_PROMQL_OUTPUT_ERROR; }
    return NETDATA_PROMQL_OK;
}

static uint32_t checkpoint_chunk(void *context __maybe_unused, const netdata_promql_chunk_t *chunk __maybe_unused,
                                  const netdata_promql_callback_control_t *control __maybe_unused,
                                  netdata_promql_bytes_t *error __maybe_unused) {
    return NETDATA_PROMQL_OK;
}

static int checkpoint_callbacks(netdata_promql_engine_t *engine, unsigned points) {
    const char *names[] = {"native-fresh-positions", "legacy-fresh-positions", "alias-basis", NULL, NULL,
                          "two-metrics-one-provider", "native-cold-seek",
                          "legacy-cold-seek", "reset-gap-cold-seek", "native-late-open", "legacy-late-open",
                          "reset-gap-late-open", "mixed-late-open", "adjacent-fresh-cursors", "interleaved-fresh-cursors",
                          "recent-legacy", "recent-negative", "recent-absolute", "recent-mixed", "recent-reset-gap",
                          "recent-cancel-preserves-prefix", "recent-partial-native-failure", "recent-partial-legacy-failure",
                          "release-inside-replayed-window", "release-to-adjacent-page",
                          "immediate-release-retained", "immediate-release-anchors",
    };
    int errors = 0;
    for(unsigned mode = 0; mode < sizeof(names) / sizeof(names[0]); mode++) {
        if(!names[mode]) continue;
        CHECKPOINT_SCENARIO test = {.engine = engine, .mode = mode, .points = points};
        if(mode == 20 && netdata_promql_control_create(engine, NULL, &test.control) != NETDATA_PROMQL_OK) {
            errors++; continue;
        }
        PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid};
        netdata_promql_provider_t provider = promql_provider(&context);
        netdata_promql_query_t *query = NULL;
        netdata_promql_report_t *report = NULL;
        uint32_t status = netdata_promql_compile(engine, promql_bytes("vector(0)"), NULL, &query, &report);
        if(report) { netdata_promql_report_release(report); report = NULL; }
        netdata_promql_precise_request_t request = {
            .header = {NETDATA_PROMQL_ABI_VERSION, sizeof(request)}, .kind = NETDATA_PROMQL_REQUEST_INSTANT,
            .start = {.unix_seconds = PROVIDER_BASE + points}, .lookback_ns = INT64_C(1000000000),
        };
        netdata_promql_output_t output = {.header = {NETDATA_PROMQL_ABI_VERSION, sizeof(output)}, .context = &test,
            .begin = checkpoint_begin, .chunk = checkpoint_chunk, .commit = discovery_commit, .abort = discovery_abort};
        if(status == NETDATA_PROMQL_OK)
            status = netdata_promql_execute_precise(query, &provider, &request, test.control, &output, &report);
        netdata_promql_query_observations_t observations = {0};
        if(report) netdata_promql_report_observations(report, &observations);
        if(report) netdata_promql_report_release(report);
        if(query) netdata_promql_query_release(query);
        if(test.control) test.errors += netdata_promql_control_release(test.control) != NETDATA_PROMQL_OK;
        netdata_promql_engine_observations_t remaining = {0};
        if(mode == 0) {
            test.errors += !test.retained_allocation.allocation;
            test.errors += netdata_promql_engine_observations(engine, &remaining) != NETDATA_PROMQL_OK;
            test.errors += remaining.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current != 64;
            test.errors += !rrdeng_read_lease_resize(&test.retained_allocation, 128);
            test.errors += netdata_promql_engine_observations(engine, &remaining) != NETDATA_PROMQL_OK;
            test.errors += remaining.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current != 128;
        }
        rrdeng_read_lease_release(&test.retained_allocation);
        rrdeng_read_lease_release(&test.retained_allocation);
        test.errors += netdata_promql_engine_observations(engine, &remaining) != NETDATA_PROMQL_OK;
        test.errors += status != (mode == 20 ? NETDATA_PROMQL_CANCELLED : NETDATA_PROMQL_OK) ||
                       remaining.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current != 0 ||
                       remaining.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current != 0;
        printf("{\"checkpoint_callback\":\"%s\",\"errors\":%d,\"status\":%u,"
               "\"next_error\":%u,\"alias_shared\":%s,\"provider_peak\":%"PRIu64
               ",\"remaining_provider\":%"PRIu64",\"cold_first_samples\":%u,\"cold_target\":%u"
               ",\"storage_points\":%"PRIu64",\"provider_folds\":%"PRIu64",\"recent_prefix_points\":%"PRIu64"}\n", names[mode], test.errors, status,
               test.next_error, test.alias_shared ? "true" : "false",
               observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].peak,
               remaining.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current, test.cold_first_samples,
               test.cold_target, test.storage_points, test.reconstruction_points, test.recent_prefix_points);
        errors += test.errors;
    }
    return errors;
}

typedef struct {
    uint64_t owned, accounting, pinned;
} CURSOR_COST;

typedef struct {
    const char *dimension;
    netdata_promql_engine_t *engine;
    CURSOR_COST open, front, replay;
    uint64_t lease_bytes, points, folds, elapsed_us, counter_prefix;
    bool gauge;
    int errors;
} PREFIX_COST;

static CURSOR_COST cursor_cost(PREFIX_COST *test, const netdata_promql_engine_observations_t *base) {
    netdata_promql_engine_observations_t now = {0};
    test->errors += netdata_promql_engine_observations(test->engine, &now) != NETDATA_PROMQL_OK;
    return (CURSOR_COST){
        .owned = now.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current - base->memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current +
                 now.memory[NETDATA_PROMQL_MEMORY_WORKSPACE].current - base->memory[NETDATA_PROMQL_MEMORY_WORKSPACE].current,
        .accounting = now.memory[NETDATA_PROMQL_MEMORY_ACCOUNTING].current - base->memory[NETDATA_PROMQL_MEMORY_ACCOUNTING].current,
        .pinned = now.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current - base->memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current,
    };
}

static uint32_t prefix_cost_begin(void *handle, const netdata_promql_output_header_t *header __maybe_unused,
                                  const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PREFIX_COST *test = handle;
    PROMQL_SELECTION_STATS stats = {0};
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
                                      .selection_stats = &stats};
    netdata_promql_provider_t provider = promql_provider(&context);
    netdata_promql_bounds_t bounds = {(int64_t)(PROVIDER_BASE + 1) * 1000, (int64_t)(PROVIDER_BASE + 256) * 1000};
    const netdata_promql_accounting_context_t *account = NULL;
    void *query = NULL;
    netdata_promql_series_open_t series = {0};
    netdata_promql_cursor_open_t cursor = {0};
    if(netdata_promql_callback_accounting(control, &account) != NETDATA_PROMQL_OK ||
       provider.query_open(provider.context, bounds, control, &query, error) != NETDATA_PROMQL_OK ||
       !checkpoint_series(&provider, query, test->dimension, false, bounds, control, &series)) {
        test->errors++; goto finished;
    }
    usec_t started = now_monotonic_usec();
    for(unsigned target = 1; target < 256; target++) {
        netdata_promql_bounds_t window = {(int64_t)(PROVIDER_BASE + target) * 1000,
                                          (int64_t)(PROVIDER_BASE + target + 1) * 1000};
        netdata_promql_sample_t samples[2];
        netdata_promql_point_t terminal;
        uint32_t status = NETDATA_PROMQL_OK;
        if(provider.cursor_open(provider.context, series.handle, window, control, &cursor, error) != NETDATA_PROMQL_OK) {
            test->errors++; break;
        }
        unsigned count = checkpoint_forward(&provider, cursor.handle, window.end_ms, control, samples, 2, &status, error);
        if(status != NETDATA_PROMQL_OK) { test->errors++; break; }
        test->errors += count != 2;
        for(unsigned index = 0; index < count; index++) {
            const netdata_promql_sample_t *point = &samples[index];
            double value = test->gauge ? 2 : 2.0 * (target + index);
            test->errors += point->time_ms != (int64_t)(PROVIDER_BASE + target + index) * 1000 ||
                point->value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                point->value.payload.float_bits != netdata_promql_double_bits(value);
        }
        test->errors += provider.cursor_next(provider.context, cursor.handle, window.end_ms, control, &terminal, error) != NETDATA_PROMQL_END;
        provider.cursor_close(provider.context, cursor.handle, account);
        cursor = (netdata_promql_cursor_open_t){0};
    }
    test->elapsed_us = now_monotonic_usec() - started;
finished:
    test->points = context.storage_points[0];
    test->folds = context.reconstruction_points;
    netdata_promql_engine_observations_t baseline = {0};
    if(!test->errors && !test->gauge) {
        // A single native or legacy page has 256 increments of two. Stop halfway
        // between slots, then close at the exact end without requesting EOF.
        if(provider.cursor_open(provider.context, series.handle, bounds, control, &cursor, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto close;
        }
        netdata_promql_point_t point;
        int64_t stop = (int64_t)PROVIDER_BASE * 1000 + 127500;
        test->errors += checkpoint_verify_points(&provider, cursor.handle, provider.cursor_next, 1, 127, control, error) ||
            provider.cursor_next(provider.context, cursor.handle, stop, control, &point, error) != NETDATA_PROMQL_BEFORE_NEXT ||
            context.storage_points[0] - test->points != 127 || context.reconstruction_points - test->folds != 127 ||
            checkpoint_verify_points(&provider, cursor.handle, provider.cursor_next, 128, 256, control, error);
        provider.cursor_close(provider.context, cursor.handle, account);
        cursor = (netdata_promql_cursor_open_t){0};
        test->errors += context.storage_points[0] - test->points != 256 || context.reconstruction_points - test->folds != 256;
    }
    if(!test->errors && test->gauge) {
        netdata_promql_allocation_handle_t *one = NULL;
        if(netdata_promql_engine_observations(test->engine, &baseline) != NETDATA_PROMQL_OK ||
           netdata_promql_allocation_acquire(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, 0, &one) != NETDATA_PROMQL_OK) {
            test->errors++; goto close;
        }
        test->lease_bytes = cursor_cost(test, &baseline).accounting;
        netdata_promql_allocation_release(one);
        if(provider.cursor_open(provider.context, series.handle, bounds, control, &cursor, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto close;
        }
        test->open = cursor_cost(test, &baseline);
        const int64_t base = (int64_t)PROVIDER_BASE * 1000;
        netdata_promql_point_t point;
        for(unsigned i = 1; i <= 8; i++) {
            if(provider.cursor_next(provider.context, cursor.handle, base + 8000, control, &point, error) != NETDATA_PROMQL_OK ||
               point.sample.time_ms != base + i * 1000) { test->errors++; break; }
        }
        test->front = cursor_cost(test, &baseline);
        // The span shares the cursor lease. A warm front adds the reader, descriptor and PGC pin.
        test->errors += !test->lease_bytes || test->open.accounting != test->lease_bytes ||
                        test->front.accounting > 4 * test->lease_bytes || !test->front.pinned;
        // Slots 6 and 7 have already been visited. Releasing to 7 must not fold slots 1–6 again.
        uint64_t before = stats.replay_points;
        test->errors += provider.cursor_release(provider.context, cursor.handle, base + 7000, control, error) != NETDATA_PROMQL_OK;
        test->errors += stats.replay_points != before;
        CURSOR_COST released = cursor_cost(test, &baseline);
        test->errors += released.owned != test->front.owned || released.accounting != test->front.accounting ||
                        released.pinned != test->front.pinned;
        test->errors += provider.cursor_window(provider.context, cursor.handle, base + 7000, control, error) != NETDATA_PROMQL_OK;
        for(unsigned i = 7; i <= 8; i++) {
            if(provider.cursor_window_next(provider.context, cursor.handle, base + 8000, control, &point, error) != NETDATA_PROMQL_OK ||
               point.sample.time_ms != base + i * 1000 || point.sample.value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
               point.sample.value.payload.float_bits != netdata_promql_double_bits(2.0)) { test->errors++; break; }
        }
        test->replay = cursor_cost(test, &baseline);
        // A public replay now owns a decoder on the reader's existing lease and the same page.
        test->errors += test->replay.owned <= test->front.owned || test->replay.accounting != test->front.accounting ||
                        test->replay.pinned != test->front.pinned;
    }
close:
    if(cursor.handle) provider.cursor_close(provider.context, cursor.handle, account);
    if(test->lease_bytes) {
        CURSOR_COST closed = cursor_cost(test, &baseline);
        test->errors += closed.owned || closed.accounting || closed.pinned;
    }
    if(series.handle) provider.series_close(provider.context, series.handle, account);
    if(query) provider.query_close(provider.context, query, account);
    if(!test->errors && !strcmp(test->dimension, "cost_native")) {
        // A fresh query starting at second 127 needs the first 126 increments
        // once. Reading second 128 must continue from that decoder position.
        bounds.start_ms = (int64_t)(PROVIDER_BASE + 127) * 1000;
        bounds.end_ms = bounds.start_ms + 1000;
        uint64_t before = stats.counter_prefix, read = context.storage_points[0];
        query = NULL;
        series = (netdata_promql_series_open_t){0};
        cursor = (netdata_promql_cursor_open_t){0};
        test->errors += provider.query_open(provider.context, bounds, control, &query, error) != NETDATA_PROMQL_OK ||
            !checkpoint_series(&provider, query, test->dimension, false, bounds, control, &series) ||
            provider.cursor_open(provider.context, series.handle, bounds, control, &cursor, error) != NETDATA_PROMQL_OK ||
            checkpoint_verify_points(&provider, cursor.handle, provider.cursor_next, 127, 128, control, error);
        if(cursor.handle) provider.cursor_close(provider.context, cursor.handle, account);
        if(series.handle) provider.series_close(provider.context, series.handle, account);
        if(query) provider.query_close(provider.context, query, account);
        test->counter_prefix = stats.counter_prefix - before;
        test->errors += test->counter_prefix != 126 || context.storage_points[0] - read != 2;
    }
    if(test->errors) { *error = promql_bytes("moving counter window fixture failed"); return NETDATA_PROMQL_OUTPUT_ERROR; }
    return NETDATA_PROMQL_OK;
}

static int prefix_cost_fixture(netdata_promql_engine_t *engine, RRDSET *chart) {
    const char *names[] = {"cost_native", "cost_legacy", "cost_gauge"};
    for(unsigned kind = 0; kind < 3; kind++) {
        RRDDIM *metric = rrddim_add(chart, names[kind], NULL, 1, 1,
                                   kind == 2 ? RRD_ALGORITHM_ABSOLUTE : RRD_ALGORITHM_INCREMENTAL);
        if(!metric) return 1;
        for(unsigned i = 1; i <= 256; i++)
            storage_engine_store_metric(metric->tiers[0].sch, (usec_t)(PROVIDER_BASE + i) * USEC_PER_SEC,
                2, 2, 2, 1, 0, SN_FLAG_NOT_ANOMALOUS | (kind ? SP_FLAG_ORDINARY_SOURCE : SP_FLAG_COUNTER_SOURCE));
        rrddim_finalize_collection_and_check_retention(metric);
    }
    int errors = 0;
    for(unsigned repeat = 0; repeat < 6; repeat++) for(unsigned kind = 0; kind < 3; kind++) {
        PREFIX_COST test = {.dimension = names[kind], .engine = engine, .gauge = kind == 2};
        PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid};
        netdata_promql_provider_t provider = promql_provider(&context);
        netdata_promql_query_t *query = NULL;
        netdata_promql_report_t *report = NULL;
        uint32_t status = netdata_promql_compile(engine, promql_bytes("vector(0)"), NULL, &query, &report);
        if(report) { netdata_promql_report_release(report); report = NULL; }
        netdata_promql_precise_request_t request = {
            .header = {NETDATA_PROMQL_ABI_VERSION, sizeof(request)}, .kind = NETDATA_PROMQL_REQUEST_INSTANT,
            .start = {.unix_seconds = PROVIDER_BASE + 256}, .lookback_ns = INT64_C(1000000000),
        };
        netdata_promql_output_t output = {.header = {NETDATA_PROMQL_ABI_VERSION, sizeof(output)}, .context = &test,
            .begin = prefix_cost_begin, .chunk = checkpoint_chunk, .commit = discovery_commit, .abort = discovery_abort};
        if(status == NETDATA_PROMQL_OK)
            status = netdata_promql_execute_precise(query, &provider, &request, NULL, &output, &report);
        netdata_promql_query_observations_t observations = {0};
        if(report) netdata_promql_report_observations(report, &observations);
        if(report) netdata_promql_report_release(report);
        if(query) netdata_promql_query_release(query);
        netdata_promql_engine_observations_t remaining = {0};
        test.errors += status != NETDATA_PROMQL_OK || netdata_promql_engine_observations(engine, &remaining) != NETDATA_PROMQL_OK;
        test.errors += remaining.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current != 0 ||
            remaining.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current != 0;
        // All 255 narrower cursors share the query origin at second 1, so
        // counters fold 2 + 3 + ... + 256 positions from the common origin.
        if(!test.gauge) test.errors += test.points != 256 * 257 / 2 - 1 || test.folds != test.points;
        if(test.gauge) test.errors += test.points != 510 || test.folds != 0;
        printf("{\"prefix_cost\":\"%s\",\"repeat\":%u,\"errors\":%d,\"storage_points\":%"PRIu64
               ",\"provider_folds\":%"PRIu64",\"counter_prefix\":%"PRIu64",\"elapsed_us\":%"PRIu64",\"provider_peak\":%"PRIu64
               ",\"lease_bytes\":%"PRIu64",\"open_owned\":%"PRIu64",\"open_accounting\":%"PRIu64
               ",\"front_owned\":%"PRIu64",\"front_accounting\":%"PRIu64",\"front_pinned\":%"PRIu64
               ",\"replay_owned\":%"PRIu64"}\n",
               names[kind], repeat, test.errors, test.points, test.folds, test.counter_prefix, test.elapsed_us,
               observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].peak, test.lease_bytes, test.open.owned,
               test.open.accounting, test.front.owned, test.front.accounting, test.front.pinned, test.replay.owned);
        errors += test.errors;
    }
    return errors;
}

static int gauge_cadence_fixture(netdata_promql_engine_t *engine) {
    RRDSET *chart = rrdset_create(localhost, "promql_fixture", "cadence", NULL, "fixture", "fixture.cadence",
                                 "Cadence fixture", "units", "fixture", "fixture", 1, 5, RRDSET_TYPE_LINE);
    if(!chart) return 1;
    RRDDIM *gauge = rrddim_add(chart, "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    if(!gauge) { rrdset_free(chart); return 1; }
    for(unsigned t = 5; t <= 30; t += 5)
        rrddim_store_metric(gauge, (PROVIDER_BASE + t) * USEC_PER_SEC, t, SN_FLAG_NOT_ANOMALOUS);
    rrddim_finalize_collection_and_check_retention(gauge);
    // (6,29] contains 10,15,20,25. The next slot at 30 must remain outside.
    const PROVIDER_CASE test = {"gauge-off-grid", "sum_over_time(fixture_cadence[23s])", 29, 30, false, 70, 1, 0};
    int errors = provider_case(engine, &test, NULL);
    rrdset_free(chart);
    return errors;
}

static int checkpoint_pages_fixture(netdata_promql_engine_t *engine) {
    const unsigned pages[] = {16, 17, 33, 129, 513, 2049};
    const unsigned points_per_page = 4;
    RRDSET *chart = rrdset_create(localhost, "promql_fixture", "checkpoints", NULL, "fixture", "fixture.checkpoints",
                                 "Checkpoint fixture", "events", "fixture", "fixture", 1, 1, RRDSET_TYPE_LINE);
    if(!chart) return 1;
    RRDDIM *native = rrddim_add(chart, "native", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *legacy = rrddim_add(chart, "legacy", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *reset_gap = rrddim_add(chart, "reset_gap", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *legacy_negative = rrddim_add(chart, "legacy_negative", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *mixed = rrddim_add(chart, "mixed", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *partial_native = rrddim_add(chart, "partial_native", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *partial_legacy = rrddim_add(chart, "partial_legacy", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    if(!native || !legacy || !reset_gap || !legacy_negative || !mixed || !partial_native || !partial_legacy) {
        rrdset_free(chart); return 1;
    }
    RRDDIM *partial[] = {partial_native, partial_legacy};
    for(size_t kind = 0; kind < sizeof(partial) / sizeof(partial[0]); kind++) {
        storage_engine_store_change_collection_frequency(partial[kind]->tiers[1].sch, 10);
        for(unsigned endpoint = 10; endpoint <= 40; endpoint += 10)
            storage_engine_store_metric(partial[kind]->tiers[1].sch, (usec_t)(PROVIDER_BASE + endpoint) * USEC_PER_SEC,
                20, 2, 2, endpoint == 40 ? 0 : 10, 0,
                SN_FLAG_NOT_ANOMALOUS | (kind ? SP_FLAG_ORDINARY_SOURCE : SP_FLAG_COUNTER_SOURCE));
        rrddim_finalize_collection_and_check_retention(partial[kind]);
    }
    for(unsigned i = 1; i <= pages[5] * points_per_page; i++) {
        usec_t when = (usec_t)(PROVIDER_BASE + i) * USEC_PER_SEC;
        storage_engine_store_metric(native->tiers[0].sch, when, 2, 2, 2, 1, 0,
                                    SN_FLAG_NOT_ANOMALOUS | SP_FLAG_COUNTER_SOURCE);
        storage_engine_store_metric(legacy->tiers[0].sch, when, 2, 2, 2, 1, 0,
                                    SN_FLAG_NOT_ANOMALOUS | SP_FLAG_ORDINARY_SOURCE);
        double gap_value = i == 73 ? NAN : 2;
        storage_engine_store_metric(reset_gap->tiers[0].sch, when, gap_value, gap_value, gap_value,
                                    i == 73 ? 0 : 1, 0, SN_FLAG_NOT_ANOMALOUS | SP_FLAG_COUNTER_SOURCE |
                                    (i == 69 || i == 73 ? SN_FLAG_RESET : SN_FLAG_NONE));
        storage_engine_store_metric(legacy_negative->tiers[0].sch, when, -2, -2, -2, 1, 0,
                                    SN_FLAG_NOT_ANOMALOUS | SP_FLAG_ORDINARY_SOURCE);
        storage_engine_store_metric(mixed->tiers[0].sch, when, 2, 2, 2, 1, 0,
                                    SN_FLAG_NOT_ANOMALOUS | (i <= 16 ? SP_FLAG_ORDINARY_SOURCE : SP_FLAG_COUNTER_SOURCE));
        if(i % points_per_page == 0) {
            storage_engine_store_flush(native->tiers[0].sch);
            storage_engine_store_flush(mixed->tiers[0].sch);
            storage_engine_store_flush(legacy->tiers[0].sch);
            storage_engine_store_flush(reset_gap->tiers[0].sch);
            storage_engine_store_flush(legacy_negative->tiers[0].sch);
        }
    }
    rrddim_finalize_collection_and_check_retention(native);
    rrddim_finalize_collection_and_check_retention(mixed);
    rrddim_finalize_collection_and_check_retention(legacy);
    rrddim_finalize_collection_and_check_retention(reset_gap);
    rrddim_finalize_collection_and_check_retention(legacy_negative);
    int errors = 0;
    for(unsigned mode = 0; mode < 2; mode++) {
        const char *dimension = mode ? "legacy" : "native";
        uint64_t reference_peak = 0, longest_peak = 0;
        for(size_t i = 0; i < sizeof(pages) / sizeof(pages[0]); i++) {
            char name[96], expression[256];
            unsigned points = pages[i] * points_per_page;
            snprintfz(name, sizeof(name) - 1, "checkpoint-%s-%u", dimension, pages[i]);
            snprintfz(expression, sizeof(expression) - 1,
                      "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"%s\"}[%us])", dimension, points);
            PROVIDER_CASE test = {name, expression, points, points, false, (double)points * (points + 1), 1, 0};
            netdata_promql_query_observations_t observations = {0};
            errors += provider_case(engine, &test, &observations);
            uint64_t peak = observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].peak;
            if(pages[i] == 129) reference_peak = peak;
            if(pages[i] == 2049) longest_peak = peak;
        }
        // A cursor keeps one saved counter position, not one per page: a longer history adds at most a fixed slack.
        int failures = !reference_peak || !longest_peak ||
            (longest_peak > reference_peak && longest_peak - reference_peak > 12 * 1024);
        errors += failures;
        printf("{\"checkpoint_memory\":\"%s\",\"short_peak\":%"PRIu64",\"long_peak\":%"PRIu64
               ",\"errors\":%d}\n", dimension, reference_peak, longest_peak, failures);
    }
    errors += prefix_cost_fixture(engine, chart);
    errors += checkpoint_callbacks(engine, pages[5] * points_per_page);
    const PROVIDER_CASE instant_cases[] = {
        {"checkpoint-short", "fixture_checkpoints{netdata_dimension_id=\"native\"}", 64, 64, false, 128, 1, 0},
        {"checkpoint-long", "fixture_checkpoints{netdata_dimension_id=\"native\"}", 68, 68, false, 136, 1, 0},
    };
    for(size_t i = 0; i < sizeof(instant_cases) / sizeof(instant_cases[0]); i++)
        errors += provider_case(engine, &instant_cases[i], NULL);
    double gap_sum = 0;
    unsigned gap_counter = 0;
    for(unsigned i = 1; i <= pages[5] * points_per_page; i++) {
        if(i == 69 || i == 73) gap_counter = 0;
        if(i != 73) { gap_counter += 2; gap_sum += gap_counter; }
    }
    unsigned points = pages[5] * points_per_page;
    char gap_expression[256], alias_expression[256], negative_expression[256];
    snprintfz(gap_expression, sizeof(gap_expression) - 1,
              "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"reset_gap\"}[%us])", points);
    snprintfz(alias_expression, sizeof(alias_expression) - 1,
              "{__name__=\"fixture.checkpoints\",netdata_dimension_id=\"reset_gap\"}+"
              "fixture_checkpoints{netdata_dimension_id=\"reset_gap\"}");
    snprintfz(negative_expression, sizeof(negative_expression) - 1,
              "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"legacy_negative\"}[%us])", points);
    const PROVIDER_CASE counter_values[] = {
        {"checkpoint-reset-gap", gap_expression, points, points, false, gap_sum, 1, 0},
        {"checkpoint-reset-gap-alias", alias_expression, points, points, false, 2.0 * gap_counter, 1, 0},
        {"checkpoint-negative", negative_expression, points, points, false, -(double)points * (points + 1), 1, 0},
        {"checkpoint-absolute", negative_expression, points, points, true, (double)points * (points + 1), 1, 0},
    };
    for(size_t i = 0; i < sizeof(counter_values) / sizeof(counter_values[0]); i++)
        errors += provider_case(engine, &counter_values[i], NULL);
    rrdset_free(chart);
    return errors;
}

int promql_live_provider_fixture(void) {
    if(netdata_promql_abi_version() != NETDATA_PROMQL_ABI_VERSION) return 1;
    RRDSET *chart = rrdset_create(localhost, "promql_fixture", "provider", NULL, "fixture", "fixture.provider",
                                 "Provider fixture", "KiB", "fixture", "fixture", 1, 1, RRDSET_TYPE_LINE);
    if(!chart) return 1;
    RRDDIM *mixed = rrddim_add(chart, "mixed", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDDIM *positive = rrddim_add(chart, "positive", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *negative = rrddim_add(chart, "negative", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *legacy = rrddim_add(chart, "legacy", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *gauge = rrddim_add(chart, "gauge", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDDIM *reset_gap = rrddim_add(chart, "reset_gap", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *seam = rrddim_add(chart, "seam", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *seam_negative = rrddim_add(chart, "seam_negative", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *seam_native = rrddim_add(chart, "seam_native", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    if(!mixed || !positive || !negative || !legacy || !gauge || !reset_gap || !seam || !seam_negative ||
       !seam_native) { rrdset_free(chart); return 1; }
    rrdlabels_add(chart->rrdlabels, "__name__", "chart-value", RRDLABEL_SRC_AUTO);
    rrdlabels_add(chart->rrdlabels, "netdata_units", "chart-units", RRDLABEL_SRC_AUTO);
    for(unsigned i = 1; i <= 4097; i++) {
        usec_t when = (usec_t)(PROVIDER_BASE + i) * USEC_PER_SEC;
        rrddim_set_algorithm(chart, mixed, i <= 4 ? RRD_ALGORITHM_ABSOLUTE : RRD_ALGORITHM_INCREMENTAL);
        rrddim_store_metric(mixed, when, i <= 4 ? 100 : i == 10 ? NAN : 1,
                            SN_FLAG_NOT_ANOMALOUS | (i == 12 ? SN_FLAG_RESET : SN_FLAG_NONE));
        rrddim_store_metric(positive, when, 2, SN_FLAG_NOT_ANOMALOUS | (i == 20 ? SN_FLAG_RESET : SN_FLAG_NONE));
        rrddim_store_metric(negative, when, -2, SN_FLAG_NOT_ANOMALOUS);
        storage_engine_store_metric(legacy->tiers[0].sch, when, -2, -2, -2, 1, 0,
                                    SN_FLAG_NOT_ANOMALOUS | SP_FLAG_ORDINARY_SOURCE);
        rrddim_store_metric(gauge, when, i >= 6 && i <= 8 ? NAN : 5, SN_FLAG_NOT_ANOMALOUS);
        if(i == 8) storage_engine_store_flush(gauge->tiers[0].sch);
        rrddim_store_metric(reset_gap, when, i == 1 ? 50 : i == 2 ? NAN : 2,
                            SN_FLAG_NOT_ANOMALOUS | (i == 2 ? SN_FLAG_RESET : SN_FLAG_NONE));
    }
    // Direct tier writers make the retained fine/coarse boundary independent of collection aggregation.
    RRDDIM *seams[] = {seam, seam_negative, seam_native};
    for(size_t d = 0; d < sizeof(seams) / sizeof(seams[0]); d++) {
        storage_engine_store_change_collection_frequency(seams[d]->tiers[1].sch, 10);
        for(unsigned i = 1; i <= 20; i++)
            storage_engine_store_metric(seams[d]->tiers[0].sch, (usec_t)(PROVIDER_BASE + i) * USEC_PER_SEC,
                2, 2, 2, 1, 0, SN_FLAG_NOT_ANOMALOUS | SP_FLAG_COUNTER_SOURCE);
        for(unsigned i = 10; i <= 40; i += 10) {
            double sum = d == 1 ? -10 : 10;
            storage_engine_store_metric(seams[d]->tiers[1].sch, (usec_t)(PROVIDER_BASE + i) * USEC_PER_SEC,
                sum, sum / 10, sum / 10, 10, 0,
                SN_FLAG_NOT_ANOMALOUS | (d == 2 ? SP_FLAG_COUNTER_SOURCE : SP_FLAG_ORDINARY_SOURCE));
        }
        rrddim_finalize_collection_and_check_retention(seams[d]);
    }
    rrddim_finalize_collection_and_check_retention(mixed);
    rrddim_finalize_collection_and_check_retention(positive);
    rrddim_finalize_collection_and_check_retention(negative);
    rrddim_finalize_collection_and_check_retention(legacy);
    rrddim_finalize_collection_and_check_retention(gauge);
    rrddim_finalize_collection_and_check_retention(reset_gap);
    netdata_promql_engine_t *engine = NULL;
    int errors = netdata_promql_engine_create(NULL, &engine) != NETDATA_PROMQL_OK;
    const PROVIDER_CASE cases[] = {
        {"legacy-start", "{__name__=\"fixture.provider\",netdata_dimension_id=\"mixed\"}", 7, 30, false, 403.00000000000006, 1, 0},
        {"anchored-start", "fixture_provider{netdata_dimension_id=\"mixed\"}", 7, 1, false, 3, 1, 0},
        {"gap-prefix", "fixture_provider{netdata_dimension_id=\"mixed\"}", 11, 1, false, 6, 1, 0},
        {"reset-gap-prefix", "fixture_provider{netdata_dimension_id=\"reset_gap\"}", 3, 1, false, 2, 1, 0},
        {"alias-common-basis", "{__name__=\"fixture.provider\",netdata_dimension_id=\"mixed\"}+fixture_provider{netdata_dimension_id=\"mixed\"}", 7, 30, false, 806.00000000000011, 1, 0},
        {"aliases-logical", "sum({__name__=~\"fixture[._]provider\",netdata_dimension_id=\"positive\"})", 4, 30, false, 16, 1, 0},
        {"empty-grid", "fixture_provider{netdata_dimension_id=\"mixed\"}", 10, 30, false, 0, 0, 0},
        {"reset", "fixture_provider{netdata_dimension_id=\"mixed\"}", 12, 30, false, 1, 1, 0},
        {"positive-counter", "fixture_provider{netdata_dimension_id=\"negative\"}", 4, 30, false, 8, 1, 0},
        {"legacy-negative", "fixture_provider{netdata_dimension_id=\"legacy\"}", 4, 30, false, -8, 1, 0},
        {"legacy-absolute", "fixture_provider{netdata_dimension_id=\"legacy\"}", 4, 30, true, 8, 1, 0},
        {"average-overlap", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", 5, 30, false, 5, 1, 0},
        {"average-overlap-anchor", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", 5, 30, false, 5, 1, 0},
        {"release-successor-retained", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", 5, 30, false, 5, 1, 0},
        {"release-successor-anchor", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", 5, 30, false, 5, 1, 0},
        {"rate-overlap", "rate(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", 5, 30, false, 0, 1, 0},
        {"average-forward", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", 4, 30, false, 5, 1, 0},
        {"average-sparse", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", 8, 30, false, 5, 1, 0},
        {"average-sparse-overlap", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", 9, 30, false, 5, 1, 0},
        {"minimum-sparse-reset", "min_over_time(fixture_provider{netdata_dimension_id=\"reset_gap\"}[4s])", 5, 30, false, 2, 1, 0},
        {"stale-selector", "fixture_provider{netdata_dimension_id=\"gauge\"}", 7, 30, false, 0, 0, 0},
        // Look up 5.5s and 6.5s. The marker at 6s ends lookback before the latter lookup.
        {"before-stale", "fixture_provider{netdata_dimension_id=\"gauge\"} offset 500ms", 6, 30, false, 5, 1, 0},
        {"after-stale", "fixture_provider{netdata_dimension_id=\"gauge\"} offset 500ms", 7, 30, false, 0, 0, 0},
        {"timestamp-before-stale", "timestamp(fixture_provider{netdata_dimension_id=\"gauge\"} offset 500ms)", 6, 30, false, PROVIDER_BASE + 5, 1, 0},
        {"timestamp-after-stale", "timestamp(fixture_provider{netdata_dimension_id=\"gauge\"} offset 500ms)", 7, 30, false, 0, 0, 0},
        // The lookup is at 5s and the range of the first selector is (2s, 4s], inside the bounds of the query.
        {"timestamp-own-range", "timestamp(fixture_provider{netdata_dimension_id=\"gauge\"} @ 1700002805 offset 1s)+0*fixture_provider{netdata_dimension_id=\"gauge\"}", 5, 2, false, PROVIDER_BASE + 4, 1, 0},
        // Two selectors of one legacy counter with ranges of their own, 10s apart, reconstruct from one basis.
        {"ranges-common-basis", "fixture_provider{netdata_dimension_id=\"legacy\"}-fixture_provider{netdata_dimension_id=\"legacy\"} offset 10s", 20, 1, false, -20, 1, 0},
        // (3s, 8s] still contains two live fives. Its last three seconds contain no live samples.
        {"last-across-stale", "last_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[5s])", 8, 30, false, 5, 1, 0},
        {"timestamp-of-last", "timestamp(last_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[5s]))", 8, 30, false, PROVIDER_BASE + 8, 1, 0},
        {"present-across-stale", "present_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[5s])", 8, 30, false, 1, 1, 0},
        {"count-across-stale", "count_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[5s])", 8, 30, false, 2, 1, 0},
        {"present-only-stale", "present_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[3s])", 8, 30, false, 0, 0, 0},
        {"count-only-stale", "count_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[3s])", 8, 30, false, 0, 0, 0},
        // The live sequence 50, 2, 4 spans the hole at 2s. Only 50 to 2 is a reset.
        {"changes-across-stale", "changes(fixture_provider{netdata_dimension_id=\"reset_gap\"}[4s])", 4, 30, false, 2, 1, 0},
        {"resets-across-stale", "resets(fixture_provider{netdata_dimension_id=\"reset_gap\"}[4s])", 4, 30, false, 1, 1, 0},
        {"gauge", "fixture_provider{netdata_dimension_id=\"gauge\"}", 4, 30, false, 5, 1, 0},
        {"fine-coarse-fine", "fixture_provider{netdata_dimension_id=\"seam\"}", 20, 30, false, 40, 1, 0},
        {"fine-coarse-first", "fixture_provider{netdata_dimension_id=\"seam\"}", 30, 40, false, 50, 1, 0},
        {"fine-coarse-last", "fixture_provider{netdata_dimension_id=\"seam\"}", 40, 50, false, 60, 1, 0},
        {"fine-coarse-negative", "fixture_provider{netdata_dimension_id=\"seam_negative\"}", 40, 50, false, 20, 1, 0},
        {"fine-coarse-absolute", "fixture_provider{netdata_dimension_id=\"seam_negative\"}", 40, 50, true, 60, 1, 0},
        {"fine-coarse-native", "fixture_provider{netdata_dimension_id=\"seam_native\"}", 40, 50, false, 60, 1, 0},
        {"fine-coarse-alias", "{__name__=\"fixture.provider\",netdata_dimension_id=\"seam\"}+fixture_provider{netdata_dimension_id=\"seam\"}", 40, 50, false, 120, 1, 0},
        {"fine-coarse-replay", "sum_over_time(fixture_provider{netdata_dimension_id=\"seam\"}[40s])", 40, 50, false, 530, 1, 0},
        // The middle two of the 22 live counter values 2, 4, ..., 40, 50, 60 are 22 and 24.
        {"fine-coarse-anchor-window", "quantile_over_time(.5,fixture_provider{netdata_dimension_id=\"seam\"}[40s])", 40, 50, false, 23, 1, 0},
        {"reserved-chart-labels", "fixture_provider{netdata_dimension_id=\"gauge\",netdata_chart_label___name__=\"chart-value\",netdata_units=\"KiB\",netdata_chart_label_netdata_units=\"chart-units\"}", 4, 30, false, 5, 1, 0},
        {"backed-quantile", "quantile_over_time(.5, fixture_provider{netdata_dimension_id=\"positive\"}[4096s])", 4097, 30, false, 4061, 1, 0},
    };
    if(engine) {
        errors += promql_metadata_reference_fixture(engine, chart, gauge);
        for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++)
            errors += provider_case(engine, &cases[i], NULL);
        errors += gauge_cadence_fixture(engine);
        errors += checkpoint_pages_fixture(engine);
        errors += promql_output_fixture(engine);
        errors += promql_request_fixture(engine);
        errors += promql_api_fixture();
        errors += mqtt_ng_source_unittest();
        errors += promql_aclk_source_fixture(engine);
#ifdef NETDATA_INTERNAL_CHECKS
        errors += promql_description_sort_fixture(engine);
#endif
        netdata_promql_selector_t *selector = NULL;
        netdata_promql_report_t *report = NULL;
        uint32_t status = netdata_promql_selector_compile(engine, promql_bytes("fixture_provider"), NULL, &selector, &report);
        errors += status != NETDATA_PROMQL_OK;
        if(report) netdata_promql_report_release(report);
        if(selector) {
            int64_t base = (int64_t)PROVIDER_BASE * 1000;
            errors += discovery_case(engine, selector, "negative", (netdata_promql_bounds_t){-2000, -1000}, 0);
            errors += discovery_case(engine, selector, "reversed", (netdata_promql_bounds_t){base + 2000, base + 1000}, 0);
            errors += discovery_case(engine, selector, "between-seconds", (netdata_promql_bounds_t){base + 1001, base + 1999}, 0);
            errors += discovery_case(engine, selector, "zero", (netdata_promql_bounds_t){0, 0}, 0);
            errors += discovery_case(engine, selector, "positive-wide", (netdata_promql_bounds_t){1, INT64_MAX}, 9);
            errors += discovery_case(engine, selector, "full-clock", (netdata_promql_bounds_t){INT64_MIN, INT64_MAX}, 9);
            errors += discovery_case(engine, selector, "future-wide", (netdata_promql_bounds_t){INT64_MAX - 999, INT64_MAX}, 0);
            netdata_promql_selector_release(selector);
        }
        errors += promql_operations_fixture(engine);
        netdata_promql_engine_release(engine);
    }
    rrdset_free(chart);
    return errors;
}
