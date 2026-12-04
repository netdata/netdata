// SPDX-License-Identifier: GPL-3.0-or-later

#include "provider-internal.h"
#include "database/rrd.h"
#include "database/rrddim-collection.h"
#include "daemon/config/netdata-conf-directories.h"
#include "aclk/mqtt_websockets/mqtt_ng.h"
#include "web/rtc/webrtc.h"

#define PROVIDER_BASE ((time_t)1700002800)

int promql_output_fixture(netdata_promql_engine_t *engine);
int promql_request_fixture(netdata_promql_engine_t *engine);
int promql_api_fixture(void);
#ifdef NETDATA_INTERNAL_CHECKS
int promql_description_sort_fixture(netdata_promql_engine_t *engine);
#endif
int promql_aclk_source_fixture(netdata_promql_engine_t *engine);
int promql_rtc_frame_fixture(void);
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
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
        .backing_directory = netdata_configured_cache_dir};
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

static int provider_case(netdata_promql_engine_t *engine, const PROVIDER_CASE *test, const char *directory,
                         netdata_promql_query_observations_t *observed) {
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
        .backing_directory = directory, .absolute = test->absolute};
    netdata_promql_provider_t provider = promql_provider(&context);
    netdata_promql_query_t *query = NULL;
    netdata_promql_report_t *report = NULL;
    netdata_promql_result_t *result = NULL;
    uint32_t status = netdata_promql_compile(engine, promql_bytes(test->expression), NULL, &query, &report);
    if(report) { netdata_promql_report_release(report); report = NULL; }
    netdata_promql_precise_request_t request = {
        .header = {NETDATA_PROMQL_ABI_VERSION, sizeof(request)}, .kind = NETDATA_PROMQL_REQUEST_INSTANT,
        .start = {.unix_seconds = PROVIDER_BASE + test->when}, .lookback_ns = (int64_t)test->lookback * INT64_C(1000000000),
    };
    if(status == NETDATA_PROMQL_OK)
        status = netdata_promql_collect_precise(query, &provider, &request, NULL, &result, &report);
    int errors = status != test->status;
    netdata_promql_query_observations_t observations = {0};
    if(report) netdata_promql_report_observations(report, &observations);
    if(observed) *observed = observations;
    if(status == NETDATA_PROMQL_OK) {
        netdata_promql_result_info_t info = {0};
        errors += netdata_promql_result_info(result, &info) != NETDATA_PROMQL_OK;
        errors += info.series_count != test->series;
        if(test->series && info.series_count) {
            netdata_promql_point_info_t point = {0};
            errors += netdata_promql_result_point(result, 0, 0, &point) != NETDATA_PROMQL_OK;
            errors += point.value_kind != NETDATA_PROMQL_VALUE_FLOAT ||
                netdata_promql_double_from_bits(point.value_bits) != test->value ||
                point.time_ms != (int64_t)(PROVIDER_BASE + test->when) * 1000;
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
    printf("{\"provider_case\":\"%s\",\"status\":%u,\"errors\":%d,\"logical_pages\":%"PRIu64
           ",\"logical_samples\":%"PRIu64",\"cursor_points\":%"PRIu64",\"provider_folds\":%"PRIu64
           ",\"provider_peak\":%"PRIu64",\"remaining_provider\":%"PRIu64"}\n",
           test->name, status, errors, observations.pages, observations.samples_fetched,
           context.storage_points[0], context.reconstruction_points,
           observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].peak,
           remaining.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current);
    return errors;
}

typedef struct {
    netdata_promql_engine_t *engine;
    netdata_promql_control_t *control;
    unsigned mode, points;
    int errors;
    bool alias_shared, file_shared;
    uint32_t open_error, seek_error, next_error;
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

static int checkpoint_read_all(netdata_promql_provider_t *provider, void *cursor, unsigned points,
                               const netdata_promql_callback_control_t *control) {
    unsigned read = 0;
    netdata_promql_bytes_t error = {0};
    for(;;) {
        netdata_promql_page_t page;
        netdata_promql_resources_t observations;
        uint32_t status = provider->cursor_next(provider->context, cursor, control, &page, &observations, &error);
        if(status == NETDATA_PROMQL_END) return read != points;
        if(status != NETDATA_PROMQL_OK || !page.samples.len || page.samples.len > 1024) return 1;
        for(uint64_t i = 0; i < page.samples.len; i++) {
            const netdata_promql_sample_t *sample = &page.samples.data[i];
            read++;
            if(sample->time_ms != (int64_t)(PROVIDER_BASE + read) * 1000 ||
               sample->value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
               sample->value.payload.float_bits != netdata_promql_double_bits(2.0 * read)) return 1;
        }
    }
}

static int checkpoint_recent_batch(const netdata_promql_page_t *page, unsigned target, bool negative, bool reset_gap) {
    unsigned last = ((target - 1) / 4 + 1) * 4;
    int errors = page->samples.len != last - target + 1;
    for(uint64_t index = 0; index < page->samples.len; index++) {
        unsigned tick = target + (unsigned)index;
        double value = 2.0 * tick;
        if(reset_gap && tick >= 73) value = 2.0 * (tick - 73);
        else if(reset_gap && tick >= 69) value = 2.0 * (tick - 68);
        if(negative) value = -value;
        uint64_t bits = reset_gap && tick == 73 ? UINT64_C(0x7ff0000000000002) : netdata_promql_double_bits(value);
        const netdata_promql_sample_t *point = &page->samples.data[index];
        errors += point->time_ms != (int64_t)(PROVIDER_BASE + tick) * 1000 ||
            point->value.kind != NETDATA_PROMQL_VALUE_FLOAT || point->value.payload.float_bits != bits;
    }
    return errors;
}

static uint32_t checkpoint_begin(void *handle, const netdata_promql_output_header_t *header __maybe_unused,
                                  const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    CHECKPOINT_SCENARIO *test = handle;
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
                                      .backing_directory = netdata_configured_cache_dir, .absolute = test->mode == 17};
#ifdef NETDATA_PROMQL_QUALIFICATION
    context.compact_cursor_batches = test->mode == 23;
#endif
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
    if(test->mode == 21 || test->mode == 22)
        cursor_bounds.end_ms = (int64_t)(PROVIDER_BASE + 20) * 1000;
    if(netdata_promql_callback_accounting(control, &account) != NETDATA_PROMQL_OK ||
       provider.query_open(provider.context, bounds, control, &query, error) != NETDATA_PROMQL_OK ||
       !checkpoint_series(&provider, query, dimension, false, bounds, control, &series) ||
       provider.cursor_open(provider.context, series.handle, cursor_bounds, control, &cursor, error) != NETDATA_PROMQL_OK) {
        test->errors++; goto finished;
    }
    if(test->mode == 0)
        test->errors += read_allocation_fixture(test->engine, account, &test->retained_allocation);
#ifdef NETDATA_PROMQL_QUALIFICATION
    if(test->mode == 23) {
        netdata_promql_page_t held, page;
        netdata_promql_resources_t resources;
        netdata_promql_engine_observations_t before = {0}, opened = {0};
        if(netdata_promql_engine_observations(test->engine, &before) != NETDATA_PROMQL_OK ||
           provider.cursor_open(provider.context, series.handle, bounds, control, &second, error) != NETDATA_PROMQL_OK ||
           netdata_promql_engine_observations(test->engine, &opened) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        // Opening a peer holds its cursor. Decoded samples are charged on its first read.
        uint64_t extra = opened.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current -
                         before.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current;
        test->errors += extra >= second.max_page_samples * sizeof(netdata_promql_sample_t);
        if(provider.cursor_next(provider.context, cursor.handle, control, &held, &resources, error) != NETDATA_PROMQL_OK ||
           !held.samples.len ||
           provider.cursor_seek(provider.context, second.handle, (int64_t)(PROVIDER_BASE + 17) * 1000, control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_next(provider.context, second.handle, control, &page, &resources, error) != NETDATA_PROMQL_OK ||
           !page.samples.len) {
            test->errors++;
            goto finished;
        }
        test->errors += cursor.max_page_samples != 1024 || second.max_page_samples != 64;
        test->errors += page.samples.data == held.samples.data || page.samples.len > second.max_page_samples;
        test->errors += held.samples.data[0].time_ms != (int64_t)(PROVIDER_BASE + 1) * 1000 ||
                        held.samples.data[0].value.payload.float_bits != netdata_promql_double_bits(2);
        test->errors += page.samples.data[0].time_ms != (int64_t)(PROVIDER_BASE + 17) * 1000 ||
                        page.samples.data[0].value.payload.float_bits != netdata_promql_double_bits(34);
        provider.cursor_close(provider.context, cursor.handle, account);
        cursor = (netdata_promql_cursor_open_t){0};
        if(provider.cursor_open(provider.context, series.handle, bounds, control, &cursor, error) != NETDATA_PROMQL_OK)
            test->errors++;
        else
            test->errors += cursor.max_page_samples != 1024 || page.samples.data[0].time_ms != (int64_t)(PROVIDER_BASE + 17) * 1000;
        goto finished;
    }
#endif
    if(test->mode == 21 || test->mode == 22) {
        PROMQL_PHYSICAL *physical = ((PROMQL_SERIES *)series.handle)->physical;
        netdata_promql_page_t page;
        netdata_promql_resources_t observations;
        if(provider.cursor_seek(provider.context, cursor.handle, (int64_t)(PROVIDER_BASE + 20) * 1000,
                                control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        test->errors += page.samples.len != 1;
        if(page.samples.len)
            test->errors += page.samples.data[0].time_ms != (int64_t)(PROVIDER_BASE + 20) * 1000 ||
                page.samples.data[0].value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                page.samples.data[0].value.payload.float_bits != netdata_promql_double_bits(40);
        const PROMQL_CHECKPOINT *recent = promql_checkpoints_recent(physical->checkpoints);
        test->errors += !recent || recent->next != PROVIDER_BASE + 20 ||
            recent->counter_bits != netdata_promql_double_bits(20);
        test->errors += provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error) != NETDATA_PROMQL_END;
        recent = promql_checkpoints_recent(physical->checkpoints);
        test->errors += !recent || recent->next != PROVIDER_BASE + 20 ||
            recent->counter_bits != netdata_promql_double_bits(20);
        if(provider.cursor_open(provider.context, series.handle, bounds, control, &second, error) != NETDATA_PROMQL_OK ||
           provider.cursor_seek(provider.context, second.handle, (int64_t)(PROVIDER_BASE + 30) * 1000,
                                control, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        uint64_t before = context.reconstruction_points;
        test->next_error = provider.cursor_next(provider.context, second.handle, control, &page, &observations, error);
        test->errors += test->next_error != NETDATA_PROMQL_PROVIDER_ERROR || page.samples.data != NULL || page.samples.len != 0;
        // Native decoding rejects the last point before the provider fold; legacy decoding reaches that fold.
        test->errors += context.reconstruction_points - before != (test->mode == 21 ? 2U : 3U);
        test->errors += provider.cursor_next(provider.context, second.handle, control, &page, &observations, error) != test->next_error;
        recent = promql_checkpoints_recent(physical->checkpoints);
        const PROMQL_CHECKPOINT *last = promql_checkpoints_last(physical->checkpoints);
        test->errors += !recent || recent->next != PROVIDER_BASE + 20 ||
            recent->counter_bits != netdata_promql_double_bits(20);
        test->errors += !last || last->next != PROVIDER_BASE + 10 || physical->query->checkpoints.file != NULL;
        goto finished;
    }
    if(test->mode == 14 || test->mode == 20) {
        PROMQL_PHYSICAL *physical = ((PROMQL_SERIES *)series.handle)->physical;
        netdata_promql_page_t page;
        netdata_promql_resources_t observations;
        if(provider.cursor_seek(provider.context, cursor.handle, (int64_t)(PROVIDER_BASE + 2) * 1000,
                                control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        const PROMQL_CHECKPOINT *recent = promql_checkpoints_recent(physical->checkpoints);
        test->errors += !recent || recent->next != PROVIDER_BASE + 2 ||
            recent->counter_bits != netdata_promql_double_bits(2);
        if(test->mode == 20) {
            test->errors += netdata_promql_control_cancel(test->control) != NETDATA_PROMQL_OK;
            test->next_error = provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error);
            test->errors += test->next_error != NETDATA_PROMQL_CANCELLED || page.samples.data != NULL || page.samples.len != 0;
            recent = promql_checkpoints_recent(physical->checkpoints);
            test->errors += !recent || recent->next != PROVIDER_BASE + 2 ||
                recent->counter_bits != netdata_promql_double_bits(2);
            goto finished;
        }
        provider.cursor_close(provider.context, cursor.handle, account);
        cursor = (netdata_promql_cursor_open_t){0};
        int64_t when = (int64_t)(PROVIDER_BASE + 3) * 1000;
        if(provider.cursor_open(provider.context, series.handle, bounds, control, &cursor, error) != NETDATA_PROMQL_OK ||
           provider.cursor_seek(provider.context, cursor.handle, when, control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_open(provider.context, series.handle, bounds, control, &second, error) != NETDATA_PROMQL_OK ||
           provider.cursor_seek(provider.context, second.handle, when, control, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        for(unsigned pass = 0; pass < 2; pass++) {
            // The second cursor replaces shared state before the first resumes its restored prefix.
            void *active = pass ? cursor.handle : second.handle;
            if(provider.cursor_next(provider.context, active, control, &page, &observations, error) != NETDATA_PROMQL_OK) {
                test->errors++; goto finished;
            }
            test->errors += page.samples.len != 2;
            for(uint64_t index = 0; index < page.samples.len; index++) {
                const netdata_promql_sample_t *point = &page.samples.data[index];
                test->errors += point->time_ms != when + (int64_t)index * 1000 ||
                    point->value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                    point->value.payload.float_bits != netdata_promql_double_bits(6.0 + 2.0 * index);
            }
            recent = promql_checkpoints_recent(physical->checkpoints);
            const PROMQL_CHECKPOINT *last = promql_checkpoints_last(physical->checkpoints);
            test->errors += !recent || recent->next != PROVIDER_BASE + 3 ||
                recent->counter_bits != netdata_promql_double_bits(4);
            test->errors += !last || last->next != PROVIDER_BASE + 1 || physical->query->checkpoints.file != NULL;
        }
        test->errors += context.reconstruction_points != 10;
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
            netdata_promql_page_t page;
            netdata_promql_resources_t observations;
            if(provider.cursor_seek(provider.context, cursor.handle, when, control, error) != NETDATA_PROMQL_OK ||
               provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error) != NETDATA_PROMQL_OK) {
                test->errors++; goto finished;
            }
            test->errors += checkpoint_recent_batch(&page, target, test->mode == 16, test->mode == 19);
            const PROMQL_CHECKPOINT *last = promql_checkpoints_last(physical->checkpoints);
            test->errors += !last || last->next != PROVIDER_BASE + 1 || physical->query->checkpoints.file != NULL;
        }
        test->recent_prefix_points = context.reconstruction_points;
        test->errors += context.reconstruction_points != 9;
        const unsigned ordinary[] = {1, 2, 4, 17, 18, 19, 16};
        const unsigned resets[] = {70, 71, 72, 74, 75, 76, 73, 69, 70};
        const unsigned *targets = test->mode == 19 ? resets : ordinary;
        size_t targets_count = test->mode == 19 ? sizeof(resets) / sizeof(resets[0]) : sizeof(ordinary) / sizeof(ordinary[0]);
        for(size_t i = 0; i < targets_count; i++) {
            provider.cursor_close(provider.context, cursor.handle, account);
            cursor = (netdata_promql_cursor_open_t){0};
            netdata_promql_page_t page;
            netdata_promql_resources_t observations;
            if(provider.cursor_open(provider.context, series.handle, bounds, control, &cursor, error) != NETDATA_PROMQL_OK ||
               provider.cursor_seek(provider.context, cursor.handle, (int64_t)(PROVIDER_BASE + targets[i]) * 1000,
                                    control, error) != NETDATA_PROMQL_OK ||
               provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error) != NETDATA_PROMQL_OK) {
                test->errors++; goto finished;
            }
            test->errors += checkpoint_recent_batch(&page, targets[i], test->mode == 16, test->mode == 19);
            test->errors += !physical->basis_selected || physical->anchored != (test->mode == 13 || test->mode == 19);
        }
        goto finished;
    }
    if(test->mode >= 9) {
        int64_t when = (int64_t)(PROVIDER_BASE + test->cold_target) * 1000;
        double expected = 2.0 * (test->cold_target - (test->mode == 11 ? 73 : 0));
        for(unsigned pass = 0; pass < 2; pass++) {
            netdata_promql_page_t page;
            netdata_promql_resources_t observations;
            void *handle = pass ? second.handle : cursor.handle;
            uint32_t status = provider.cursor_next(provider.context, handle, control, &page, &observations, error);
            test->errors += status != NETDATA_PROMQL_OK;
            if(status != NETDATA_PROMQL_OK) goto finished;
            test->errors += !page.samples.len || page.samples.data[0].time_ms != when ||
                page.samples.data[0].value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                page.samples.data[0].value.payload.float_bits != netdata_promql_double_bits(expected);
            PROMQL_PHYSICAL *physical = ((PROMQL_SERIES *)series.handle)->physical;
            test->errors += !physical->basis_selected || physical->anchored != (test->mode == 9 || test->mode == 11);
            if(pass) break;
            test->cold_first_samples = (unsigned)page.samples.len;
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
        netdata_promql_page_t page;
        netdata_promql_resources_t observations;
        uint32_t status = provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error);
        if(status != NETDATA_PROMQL_OK || !page.samples.len || page.samples.len > 1024) {
            test->errors++; goto finished;
        }
        for(uint64_t i = 0; i < page.samples.len; i++)
            test->errors += page.samples.data[i].time_ms != (int64_t)(PROVIDER_BASE + i + 1) * 1000 ||
                page.samples.data[i].value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                page.samples.data[i].value.payload.float_bits != netdata_promql_double_bits(2.0 * (i + 1));
        test->cold_first_samples = (unsigned)page.samples.len;
        test->cold_target = test->points / 2 + 1;
        int64_t when = (int64_t)(PROVIDER_BASE + test->cold_target) * 1000;
        if(page.samples.data[page.samples.len - 1].time_ms >= when || test->cold_target <= 73) {
            test->errors++; goto finished;
        }
        // The skipped reset/gap prefix must still contribute to the same query basis.
        double expected = 2.0 * (test->cold_target - (test->mode == 8 ? 73 : 0));
        status = provider.cursor_seek(provider.context, cursor.handle, when, control, error);
        if(status == NETDATA_PROMQL_OK)
            status = provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error);
        test->errors += status != NETDATA_PROMQL_OK;
        if(status == NETDATA_PROMQL_OK)
            test->errors += !page.samples.len || page.samples.data[0].time_ms != when ||
                page.samples.data[0].value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                page.samples.data[0].value.payload.float_bits != netdata_promql_double_bits(expected);
        test->errors += context.reconstruction_points < test->cold_target ||
            context.storage_points[0] < context.reconstruction_points;
        goto finished;
    }
    test->errors += checkpoint_read_all(&provider, cursor.handle, test->points, control);
    PROMQL_PROVIDER_QUERY *owned = query;
    if(!owned->checkpoints.file) { test->errors++; goto finished; }
    if(test->mode == 2 || test->mode == 5) {
        test->errors += !checkpoint_series(&provider, query, test->mode == 5 ? "legacy" : "native",
                                           test->mode == 2, bounds, control, &other);
        if(!other.handle) goto finished;
        test->alias_shared = ((PROMQL_SERIES *)series.handle)->physical == ((PROMQL_SERIES *)other.handle)->physical;
        test->errors += test->alias_shared != (test->mode == 2);
        PROMQL_FILE *file = owned->checkpoints.file;
        test->errors += provider.cursor_open(provider.context, other.handle, bounds, control, &second, error) != NETDATA_PROMQL_OK;
        if(second.handle) test->errors += checkpoint_read_all(&provider, second.handle, test->points, control);
        test->file_shared = file == owned->checkpoints.file;
        test->errors += !test->file_shared;
    }
    if(test->mode == 3 || test->mode == 4) {
        int64_t target = (int64_t)(PROVIDER_BASE + test->points / 2) * 1000;
        netdata_promql_page_t prepared;
        netdata_promql_resources_t observations;
        if(provider.cursor_seek(provider.context, cursor.handle, target, control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_next(provider.context, cursor.handle, control, &prepared, &observations, error) != NETDATA_PROMQL_OK) {
            test->errors++; goto finished;
        }
        const PROMQL_CHECKPOINT *recent = promql_checkpoints_recent(((PROMQL_SERIES *)series.handle)->physical->checkpoints);
        test->errors += !recent || recent->next != target / 1000;
        target += 1000;
        // Only this query's anonymous checkpoint file is truncated; DBengine files remain intact.
        if(ftruncate(owned->checkpoints.file->fd, 0)) { test->errors++; goto finished; }
        if(test->mode == 3) {
            PROMQL_PHYSICAL *physical = ((PROMQL_SERIES *)series.handle)->physical;
            size_t references = physical->references;
            netdata_promql_engine_observations_t before = {0}, after = {0};
            test->errors += netdata_promql_engine_observations(test->engine, &before) != NETDATA_PROMQL_OK;
            netdata_promql_bounds_t later = {target, bounds.end_ms};
            test->open_error = provider.cursor_open(provider.context, series.handle, later, control, &second, error);
            test->errors += netdata_promql_engine_observations(test->engine, &after) != NETDATA_PROMQL_OK;
            test->errors += test->open_error != NETDATA_PROMQL_PROVIDER_ERROR || second.handle != NULL ||
                physical->references != references ||
                before.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current != after.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current;
        }
        else {
            test->seek_error = provider.cursor_seek(provider.context, cursor.handle, target, control, error);
            netdata_promql_page_t page;
            netdata_promql_resources_t observations;
            test->next_error = provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error);
            test->errors += test->seek_error != NETDATA_PROMQL_PROVIDER_ERROR || test->next_error != test->seek_error ||
                page.samples.data != NULL || page.samples.len != 0;
        }
    }
    else {
        const unsigned targets[] = {1, test->points / 2 + 1, 33, test->points - 3, 17};
        for(size_t i = 0; i < sizeof(targets) / sizeof(targets[0]); i++) {
            int64_t when = (int64_t)(PROVIDER_BASE + targets[i]) * 1000;
            netdata_promql_page_t page;
            netdata_promql_resources_t observations;
            uint32_t status = provider.cursor_seek(provider.context, cursor.handle, when, control, error);
            if(status == NETDATA_PROMQL_OK)
                status = provider.cursor_next(provider.context, cursor.handle, control, &page, &observations, error);
            test->errors += status != NETDATA_PROMQL_OK;
            if(status == NETDATA_PROMQL_OK)
                test->errors += !page.samples.len || page.samples.data[0].time_ms != when ||
                    page.samples.data[0].value.payload.float_bits != netdata_promql_double_bits(2.0 * targets[i]);
        }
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
    const char *names[] = {"native-seeks", "legacy-seeks", "alias-basis", "failed-open-cleanup",
                          "failed-seek-sticky", "two-metrics-one-file", "native-cold-seek",
                          "legacy-cold-seek", "reset-gap-cold-seek", "native-late-open", "legacy-late-open",
                          "reset-gap-late-open", "mixed-late-open", "adjacent-fresh-cursors", "interleaved-fresh-cursors",
                          "recent-legacy", "recent-negative", "recent-absolute", "recent-mixed", "recent-reset-gap",
                          "recent-cancel-preserves-prefix", "recent-partial-native-failure", "recent-partial-legacy-failure",
#ifdef NETDATA_PROMQL_QUALIFICATION
                          "independent-cursor-views",
#endif
    };
    int errors = 0;
    for(unsigned mode = 0; mode < sizeof(names) / sizeof(names[0]); mode++) {
        CHECKPOINT_SCENARIO test = {.engine = engine, .mode = mode, .points = points};
        if(mode == 20 && netdata_promql_control_create(engine, NULL, &test.control) != NETDATA_PROMQL_OK) {
            errors++; continue;
        }
        PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
                                          .backing_directory = netdata_configured_cache_dir};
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
        printf("{\"checkpoint_callback\":\"%s\",\"errors\":%d,\"status\":%u,\"open_error\":%u,\"seek_error\":%u,"
               "\"next_error\":%u,\"alias_shared\":%s,\"file_shared\":%s,\"provider_peak\":%"PRIu64
               ",\"remaining_provider\":%"PRIu64",\"cold_first_samples\":%u,\"cold_target\":%u"
               ",\"storage_points\":%"PRIu64",\"provider_folds\":%"PRIu64",\"recent_prefix_points\":%"PRIu64"}\n", names[mode], test.errors, status, test.open_error,
               test.seek_error, test.next_error, test.alias_shared ? "true" : "false", test.file_shared ? "true" : "false",
               observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].peak,
               remaining.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current, test.cold_first_samples,
               test.cold_target, test.storage_points, test.reconstruction_points, test.recent_prefix_points);
        errors += test.errors;
    }
    return errors;
}

typedef struct {
    const char *dimension;
    uint64_t points, folds, elapsed_us;
    bool gauge;
    int errors;
} PREFIX_COST;

static uint32_t prefix_cost_begin(void *handle, const netdata_promql_output_header_t *header __maybe_unused,
                                  const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PREFIX_COST *test = handle;
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
                                      .backing_directory = netdata_configured_cache_dir};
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
        netdata_promql_bounds_t window = {bounds.start_ms, (int64_t)(PROVIDER_BASE + target + 1) * 1000};
        netdata_promql_page_t page;
        netdata_promql_resources_t resources;
        if(provider.cursor_open(provider.context, series.handle, window, control, &cursor, error) != NETDATA_PROMQL_OK ||
           provider.cursor_seek(provider.context, cursor.handle, (int64_t)(PROVIDER_BASE + target) * 1000,
                                control, error) != NETDATA_PROMQL_OK ||
           provider.cursor_next(provider.context, cursor.handle, control, &page, &resources, error) != NETDATA_PROMQL_OK) {
            test->errors++; break;
        }
        test->errors += page.samples.len != 2;
        for(uint64_t index = 0; index < page.samples.len; index++) {
            const netdata_promql_sample_t *point = &page.samples.data[index];
            double value = test->gauge ? 2 : 2.0 * (target + index);
            test->errors += point->time_ms != (int64_t)(PROVIDER_BASE + target + index) * 1000 ||
                point->value.kind != NETDATA_PROMQL_VALUE_FLOAT ||
                point->value.payload.float_bits != netdata_promql_double_bits(value);
        }
        test->errors += provider.cursor_next(provider.context, cursor.handle, control, &page, &resources, error) != NETDATA_PROMQL_END;
        provider.cursor_close(provider.context, cursor.handle, account);
        cursor = (netdata_promql_cursor_open_t){0};
    }
    test->elapsed_us = now_monotonic_usec() - started;
finished:
    test->points = context.storage_points[0];
    test->folds = context.reconstruction_points;
    if(cursor.handle) provider.cursor_close(provider.context, cursor.handle, account);
    if(series.handle) provider.series_close(provider.context, series.handle, account);
    if(query) provider.query_close(provider.context, query, account);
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
        PREFIX_COST test = {.dimension = names[kind], .gauge = kind == 2};
        PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
                                          .backing_directory = netdata_configured_cache_dir};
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
        if(test.gauge) test.errors += test.points != 510 || test.folds != 0;
        printf("{\"prefix_cost\":\"%s\",\"repeat\":%u,\"errors\":%d,\"storage_points\":%"PRIu64
               ",\"provider_folds\":%"PRIu64",\"elapsed_us\":%"PRIu64",\"provider_peak\":%"PRIu64"}\n",
               names[kind], repeat, test.errors, test.points, test.folds, test.elapsed_us,
               observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].peak);
        errors += test.errors;
    }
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
            errors += provider_case(engine, &test, netdata_configured_cache_dir, &observations);
            uint64_t peak = observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].peak;
            if(pages[i] == 129) reference_peak = peak;
            if(pages[i] == 2049) longest_peak = peak;
        }
        // Longer history may grow only the bounded copy window, not a checkpoint timeline in RAM.
        int failures = !reference_peak || !longest_peak ||
            (longest_peak > reference_peak && longest_peak - reference_peak > 12 * 1024);
        errors += failures;
        printf("{\"checkpoint_memory\":\"%s\",\"short_peak\":%"PRIu64",\"long_peak\":%"PRIu64
               ",\"errors\":%d}\n", dimension, reference_peak, longest_peak, failures);
    }
    errors += prefix_cost_fixture(engine, chart);
    errors += checkpoint_callbacks(engine, pages[5] * points_per_page);
    const PROVIDER_CASE no_backing[] = {
        {"checkpoint-short-no-backing", "fixture_checkpoints{netdata_dimension_id=\"native\"}", 64, 64, false, 128, 1, 0},
        {"checkpoint-long-no-backing", "fixture_checkpoints{netdata_dimension_id=\"native\"}", 68, 68, false, 0, 0,
         NETDATA_PROMQL_PROVIDER_ERROR},
    };
    for(size_t i = 0; i < sizeof(no_backing) / sizeof(no_backing[0]); i++)
        errors += provider_case(engine, &no_backing[i], NULL, NULL);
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
    const PROVIDER_CASE spill_values[] = {
        {"checkpoint-reset-gap", gap_expression, points, points, false, gap_sum, 1, 0},
        {"checkpoint-reset-gap-alias", alias_expression, points, points, false, 2.0 * gap_counter, 1, 0},
        {"checkpoint-negative", negative_expression, points, points, false, -(double)points * (points + 1), 1, 0},
        {"checkpoint-absolute", negative_expression, points, points, true, (double)points * (points + 1), 1, 0},
    };
    for(size_t i = 0; i < sizeof(spill_values) / sizeof(spill_values[0]); i++)
        errors += provider_case(engine, &spill_values[i], netdata_configured_cache_dir, NULL);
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
        rrddim_store_metric(gauge, when, 5, SN_FLAG_NOT_ANOMALOUS);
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
        {"gauge", "fixture_provider{netdata_dimension_id=\"gauge\"}", 4, 30, false, 5, 1, 0},
        {"fine-coarse-fine", "fixture_provider{netdata_dimension_id=\"seam\"}", 20, 30, false, 40, 1, 0},
        {"fine-coarse-first", "fixture_provider{netdata_dimension_id=\"seam\"}", 30, 40, false, 50, 1, 0},
        {"fine-coarse-last", "fixture_provider{netdata_dimension_id=\"seam\"}", 40, 50, false, 60, 1, 0},
        {"fine-coarse-negative", "fixture_provider{netdata_dimension_id=\"seam_negative\"}", 40, 50, false, 20, 1, 0},
        {"fine-coarse-absolute", "fixture_provider{netdata_dimension_id=\"seam_negative\"}", 40, 50, true, 60, 1, 0},
        {"fine-coarse-native", "fixture_provider{netdata_dimension_id=\"seam_native\"}", 40, 50, false, 60, 1, 0},
        {"fine-coarse-alias", "{__name__=\"fixture.provider\",netdata_dimension_id=\"seam\"}+fixture_provider{netdata_dimension_id=\"seam\"}", 40, 50, false, 120, 1, 0},
        {"fine-coarse-replay", "sum_over_time(fixture_provider{netdata_dimension_id=\"seam\"}[40s])", 40, 50, false, 530, 1, 0},
        {"reserved-chart-labels", "fixture_provider{netdata_dimension_id=\"gauge\",netdata_chart_label___name__=\"chart-value\",netdata_units=\"KiB\",netdata_chart_label_netdata_units=\"chart-units\"}", 4, 30, false, 5, 1, 0},
        {"backed-quantile", "quantile_over_time(.5, fixture_provider{netdata_dimension_id=\"positive\"}[4096s])", 4097, 30, false, 4061, 1, 0},
    };
    if(engine) {
        errors += promql_metadata_reference_fixture(engine, chart, gauge);
        for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++)
            errors += provider_case(engine, &cases[i], netdata_configured_cache_dir, NULL);
        errors += checkpoint_pages_fixture(engine);
        errors += promql_output_fixture(engine);
        errors += promql_request_fixture(engine);
        errors += promql_api_fixture();
        errors += mqtt_ng_source_unittest();
        errors += promql_aclk_source_fixture(engine);
        errors += promql_rtc_frame_fixture();
#ifdef NETDATA_INTERNAL_CHECKS
        errors += promql_description_sort_fixture(engine);
        const char *peer_fixture = getenv("PROMQL_RTC_PEER_FIXTURE");
        if(peer_fixture && !strcmp(peer_fixture, "1")) errors += webrtc_promql_peer_fixture();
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
