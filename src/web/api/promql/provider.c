// SPDX-License-Identifier: GPL-3.0-or-later

#include "provider-internal.h"
#ifdef NETDATA_PROMQL_QUALIFICATION
#include "qualification.h"
#include <openssl/evp.h>

// C stdio may flush midway through a line while an engine worker writes to the same descriptor.
bool promql_qualification_record(const char *format, ...) {
    char record[2048];
    va_list args;
    va_start(args, format);
    int length = vsnprintf(record, sizeof(record), format, args);
    va_end(args);
    if(length <= 0 || (size_t)length >= sizeof(record)) return false;

    ssize_t written;
    do {
        written = write(STDERR_FILENO, record, (size_t)length);
    } while(written < 0 && errno == EINTR);
    return written == length;
}

// The provider owns this handle and its sorted labels for the entire callback.
uint32_t promql_qualification_series(uint64_t site, const void *handle) {
    const PROMQL_SERIES *series = handle;
    const PROMQL_PHYSICAL *p = series->physical;
    EVP_MD_CTX *digest = EVP_MD_CTX_create();
    if(!digest) return 0;
    unsigned char hash[32];
    bool ok = EVP_DigestInit_ex(digest, EVP_sha256(), NULL) == 1;
    for(size_t i = 0; ok && i < series->label_count; i++) {
        netdata_promql_bytes_t fields[] = {series->labels[i].name, series->labels[i].value};
        for(size_t j = 0; ok && j < 2; j++) {
            uint8_t length[8];
            for(size_t k = 0; k < sizeof(length); k++)
                length[sizeof(length) - 1 - k] = (uint8_t)(fields[j].len >> (k * 8));
            ok = EVP_DigestUpdate(digest, length, sizeof(length)) == 1 &&
                EVP_DigestUpdate(digest, fields[j].data, fields[j].len) == 1;
        }
    }
    ok = ok && EVP_DigestFinal_ex(digest, hash, NULL) == 1;
    EVP_MD_CTX_destroy(digest);
    if(!ok) return 0;
    char labels[65], metric[UUID_STR_LEN], spans[RRDENG_READ_MAX_SPANS * 160 + 1] = "";
    for(size_t i = 0; i < sizeof(hash); i++) snprintf(&labels[i * 2], 3, "%02x", hash[i]);
    uuid_unparse_lower(p->uuid, metric);
    size_t used = 0;
    for(uint32_t i = 0; i < p->span_count; i++) {
        RRDENG_READ_TIER_SPAN span = p->spans[i];
        const RRDENG_READ_PROMISE *promise = &p->promises[span.tier];
        int n = snprintf(spans + used, sizeof(spans) - used,
            "%s[%u,%" PRId64 ",%" PRId64 ",%u]", i ? "," : "", span.tier,
            (int64_t)span.first, (int64_t)span.last + span.counter_boundary_s, promise->cadence);
        if(n < 0 || (size_t)n >= sizeof(spans) - used) return 0;
        used += (size_t)n;
    }
    return promql_qualification_record("PROMQL_PLAN {\"transaction\":\"%s\",\"site\":%" PRIu64
        ",\"host\":\"%s\",\"metric\":\"%s\",\"labels\":\"%s\",\"counter\":%s,\"spans\":[%s]}\n",
        p->query->context->trace_transaction, site, p->host->host->machine_guid, metric, labels,
        p->incremental ? "true" : "false", spans);
}
#endif

#define PROMQL_STORAGE_PAGE_SAMPLES 1024U
#define PROMQL_CONCURRENT_CURSOR_SAMPLES 64U
#define PROMQL_STALE_BITS UINT64_C(0x7ff0000000000002)

typedef struct {
    PROMQL_PHYSICAL *physical;
    netdata_promql_bounds_t bounds;
    RRDENG_READER *reader;
    RRDENG_DEMAND_PAGE page;
    uint32_t reader_span, checked_boundary, sample_capacity;
    time_t next, wanted, last, recent_start;
    double counter;
    bool projection_started, ended;
#ifdef NETDATA_PROMQL_QUALIFICATION
    bool separate_samples;
#endif
    uint32_t error_status;
    netdata_promql_sample_t *samples;
    int64_t window_end_ms;
#ifdef NETDATA_PROMQL_QUALIFICATION
    uint64_t traced_positions;
    int64_t traced_first, traced_last;
    bool repeated_position;
#endif
} PROMQL_CURSOR;

static uint32_t temporary_failure(PROMQL_PROVIDER_CONTEXT *context, PROMQL_READ_FRAME *frame, int cause,
                                   netdata_promql_bytes_t *error);

static uint32_t query_open(void *context, netdata_promql_bounds_t bounds,
                            const netdata_promql_callback_control_t *control, void **out,
                            netdata_promql_bytes_t *error) {
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    PROMQL_PROVIDER_QUERY *query = promql_malloc(frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, sizeof(*query));
    if(!query) return promql_provider_error(context, "cannot account query provider", error);
    query->context = context;
    query->bounds = bounds;
    query->empty = !promql_storage_interval(bounds, &query->first, &query->last);
    *out = query;
    return NETDATA_PROMQL_OK;
}

static void promql_set_forward_range(void *handle, int64_t first_ms, int64_t step_ms, int64_t window_ms) {
    PROMQL_PROVIDER_QUERY *query = handle;
    query->forward_first_ms = first_ms;
    query->forward_step_ms = step_ms;
    query->forward_window_ms = window_ms;
    if(query->context->selection_stats) query->context->selection_stats->forward_selectors = step_ms > 0;
}

static void forward_range_work(void *handle, uint64_t folds, uint64_t max_windows, uint64_t max_resets) {
    PROMQL_PROVIDER_CONTEXT *context = ((PROMQL_PROVIDER_QUERY *)handle)->context;
    PROMQL_SELECTION_STATS *stats = context->selection_stats;
    if(!stats) return;
    promql_provider_count(context, &stats->fold_updates, folds);
    stats->max_open_windows = MAX(stats->max_open_windows, max_windows);
    stats->max_reset_events = MAX(stats->max_reset_events, max_resets);
}

static void set_tier_plan(void *handle, int64_t ceiling_ms, int64_t last_ms, bool counter, bool average,
                          int64_t implicit_first_ms) {
    PROMQL_PROVIDER_QUERY *query = handle;
    query->resolution = (RRDENG_READ_RESOLUTION){
        .max_cadence = (uint32_t)MIN(ceiling_ms / 1000, (int64_t)UINT32_MAX),
        .last_evaluation = (time_t)MAX(INT64_C(0), MIN(promql_floor_seconds(last_ms), (int64_t)nd_time_t_max())),
        .fine_tail = !counter && !average,
        .implicit_lookback_at = (time_t)MAX(INT64_C(0), MIN(promql_floor_seconds(implicit_first_ms), (int64_t)nd_time_t_max())),
    };
    query->resolution_counter = counter;
    query->resolution_average = average;
}

static PROMQL_SELECTOR_SPAN selector_span(void *handle) {
    const PROMQL_PHYSICAL *p = ((PROMQL_SERIES *)handle)->physical;
    uint32_t widest = 0;
    if(p->query->resolution.implicit_lookback_at) {
        for(uint32_t i = 0; i < p->span_count; i++) {
            uint32_t tier = p->spans[i].tier;
            if(tier) widest = MAX(widest, p->promises[tier].selector_interval);
        }
    }
    return (PROMQL_SELECTOR_SPAN){widest ? (int64_t)p->spans[0].first * 1000 : 0, (int64_t)widest * 1000};
}

static uint32_t selector_page_interval(void *handle) {
    const PROMQL_CURSOR *cursor = handle;
    const PROMQL_PHYSICAL *p = cursor->physical;
    if(!p->query->resolution.implicit_lookback_at || cursor->reader_span >= p->span_count) return 0;
    // Valued records in a returned batch all come from one page. A stale marker is never retained.
    uint32_t tier = p->spans[cursor->reader_span].tier;
    return tier ? MIN(cursor->page.cadence, p->promises[tier].selector_interval) : 0;
}

static const PROMQL_GROUP_CALLBACKS group_callbacks;
#ifdef NETDATA_PROMQL_QUALIFICATION
static const PROMQL_WINDOW_CALLBACKS window_callbacks;
#endif

const PROMQL_NATIVE_RANGE promql_native_range = {
    promql_set_forward_range, forward_range_work, set_tier_plan, selector_span, selector_page_interval, &group_callbacks,
#ifdef NETDATA_PROMQL_QUALIFICATION
    .window = &window_callbacks,
#endif
};

static void query_close(void *context __maybe_unused, void *handle,
                         const netdata_promql_accounting_context_t *account __maybe_unused) {
    PROMQL_PROVIDER_QUERY *query = handle;
    internal_fatal(query->used || query->hosts, "PromQL query closed before its provider descendants");
    promql_free(query->physical);
    promql_free(query->forward_batch);
    promql_checkpoint_backing_close(&query->checkpoints);
    promql_free(query);
}

static netdata_promql_resources_t resources(void *context __maybe_unused, void *handle __maybe_unused,
                                            const netdata_promql_accounting_context_t *account __maybe_unused) {
    // Allocation handles already include every query-owned buffer and wrapper.
    return (netdata_promql_resources_t){0};
}

static uint32_t selection_open(void *context, void *query, const netdata_promql_selection_request_t *request,
                                const netdata_promql_callback_control_t *control, void **out,
                                netdata_promql_bytes_t *error) {
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    PROMQL_SELECTION *selection = promql_malloc(frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, sizeof(*selection));
    if(!selection) return promql_provider_error(context, "cannot account metadata selection", error);
    selection->query = query;
    selection->names_only = selection->query->context->names_only;
    for(uint64_t i = 0; selection->names_only && i < request->matchers.len; i++) {
        if(!promql_read_poll(&frame)) { promql_selection_destroy(selection); return frame.interrupted; }
        netdata_promql_bytes_t name = request->matchers.data[i].name;
        selection->names_only = name.len == sizeof("__name__") - 1 &&
            !memcmp(name.data, "__name__", sizeof("__name__") - 1);
    }
    if(!promql_selection_prefilters(selection, request->matchers, frame.account)) {
        promql_selection_destroy(selection);
        return promql_provider_error(context, "cannot account metadata prefilters", error);
    }
    *out = selection;
    return NETDATA_PROMQL_OK;
}

static void selection_close(void *context __maybe_unused, void *handle,
                             const netdata_promql_accounting_context_t *account __maybe_unused) {
    promql_selection_destroy(handle);
}

static uint32_t selection_next(void *context __maybe_unused, void *handle,
                                const netdata_promql_callback_control_t *control, netdata_promql_series_open_t *out,
                                netdata_promql_provider_diagnostics_t *diagnostics, netdata_promql_bytes_t *error) {
    *diagnostics = (netdata_promql_provider_diagnostics_t){0};
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    return promql_metadata_next(handle, &frame, out, error);
}

static void series_close(void *context __maybe_unused, void *handle,
                          const netdata_promql_accounting_context_t *account __maybe_unused) {
    PROMQL_SERIES *series = handle;
    promql_physical_release(series->physical);
    promql_free(series);
}

static uint32_t cursor_restore(PROMQL_CURSOR *cursor, int64_t wanted, PROMQL_READ_FRAME *frame,
                               netdata_promql_bytes_t *error) {
    PROMQL_PHYSICAL *physical = cursor->physical;
    wanted = MAX(MAX(wanted, promql_ceil_seconds(cursor->bounds.start_ms)), INT64_C(1));
    bool ended = cursor->ended;
    if(physical->query->empty || wanted > cursor->last) { cursor->ended = true; return NETDATA_PROMQL_OK; }
    const PROMQL_CHECKPOINT *last = promql_checkpoints_last(physical->checkpoints);
    const PROMQL_CHECKPOINT *recent = promql_checkpoints_recent(physical->checkpoints);
    bool recent_ahead = recent && recent->next <= wanted && recent->next > cursor->next;
    if(!ended && cursor->projection_started && wanted >= cursor->next &&
       !recent_ahead && (wanted == cursor->next || !last || last->next <= cursor->next)) {
        cursor->wanted = (time_t)wanted;
        if(!physical->incremental) cursor->next = cursor->wanted;
        return NETDATA_PROMQL_OK;
    }
    PROMQL_CHECKPOINT checkpoint;
    bool found;
    int cause;
    if(!promql_checkpoints_find(physical->checkpoints, &physical->query->checkpoints, wanted,
                                &checkpoint, &found, frame, &cause)) {
        cursor->error_status = temporary_failure(physical->query->context, frame, cause, error);
        return cursor->error_status;
    }
    bool use_recent = found && recent && recent->next <= wanted && recent->next > checkpoint.next;
    if(use_recent)
        checkpoint = *recent;
    cursor->wanted = (time_t)wanted;
    cursor->ended = false;
    if(found && (ended || !cursor->projection_started || cursor->wanted < cursor->next ||
                 checkpoint.next > cursor->next)) {
        cursor->checked_boundary = 0;
        cursor->next = (time_t)checkpoint.next;
        cursor->counter = netdata_promql_double_from_bits(checkpoint.counter_bits);
        cursor->projection_started = true;
        cursor->recent_start = use_recent ? (time_t)checkpoint.next : 0;
    }
    else if(ended || !cursor->projection_started || cursor->wanted < cursor->next) {
        cursor->checked_boundary = 0;
        cursor->recent_start = 0;
        if(physical->checkpoints) {
            cursor->next = (time_t)checkpoint.next;
            cursor->counter = netdata_promql_double_from_bits(checkpoint.counter_bits);
            cursor->projection_started = true;
        }
        else {
            cursor->next = MIN(physical->query->first, physical->spans[0].first);
            cursor->counter = 0.0;
            cursor->projection_started = false;
        }
    }
    if(!physical->incremental) cursor->next = MAX(cursor->wanted, (time_t)1);
    return NETDATA_PROMQL_OK;
}

static void cursor_advance(PROMQL_CURSOR *cursor, time_t timestamp, uint32_t increment) {
    if(nd_time_t_add_compare(timestamp, increment, cursor->last) > 0) {
        cursor->next = cursor->last;
        cursor->ended = true;
    }
    else cursor->next = nd_time_t_add_saturating(timestamp, increment);
}

static uint32_t open_sample_cursor(void *context, void *handle, netdata_promql_bounds_t bounds,
                             const netdata_promql_callback_control_t *control, netdata_promql_cursor_open_t *out,
                             netdata_promql_bytes_t *error, PROMQL_CURSOR *group_cursor, uint32_t sample_capacity) {
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    PROMQL_PHYSICAL *physical = ((PROMQL_SERIES *)handle)->physical;
    PROMQL_PROVIDER_QUERY *query = physical->query;
    const size_t bytes = sizeof(netdata_promql_sample_t) * sample_capacity;
    bool forward = query->forward_step_ms > 0;
    if(forward && !group_cursor && query->forward_batch_in_use)
        return promql_provider_error(context, "overlapping native forward sample cursors", error);
    if(forward && !query->forward_batch) {
        query->forward_batch = promql_malloc(frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, bytes);
        if(!query->forward_batch) return promql_provider_error(context, "cannot account forward sample batch", error);
    }
    bool compact = false;
#ifdef NETDATA_PROMQL_QUALIFICATION
    compact = !group_cursor && !forward && sample_capacity == PROMQL_CONCURRENT_CURSOR_SAMPLES;
#endif
    PROMQL_CURSOR *cursor = group_cursor;
    if(!cursor) cursor = promql_malloc(frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD,
                                       sizeof(*cursor) + (forward || compact ? 0 : bytes));
    if(!cursor) return promql_provider_error(context, "cannot account bounded sample cursor", error);
    cursor->physical = physical;
    cursor->sample_capacity = sample_capacity;
    if(forward) cursor->samples = query->forward_batch;
    else if(!compact) cursor->samples = (netdata_promql_sample_t *)(cursor + 1);
#ifdef NETDATA_PROMQL_QUALIFICATION
    cursor->separate_samples = compact;
#endif
    cursor->window_end_ms = query->forward_first_ms;
    cursor->physical->references++;
    cursor->bounds = bounds;
    cursor->last = (time_t)MAX(INT64_C(0),
        MIN(promql_floor_seconds(bounds.end_ms), (int64_t)cursor->physical->query->last));
    cursor->reader_span = UINT32_MAX;
    uint32_t status = cursor_restore(cursor, promql_ceil_seconds(bounds.start_ms), &frame, error);
    if(status != NETDATA_PROMQL_OK) {
        promql_physical_release(cursor->physical);
        if(!group_cursor) promql_free(cursor);
        return status;
    }
    if(forward && !group_cursor) query->forward_batch_in_use = true;
    *out = (netdata_promql_cursor_open_t){cursor, sample_capacity};
    PROMQL_PROVIDER_CONTEXT *owner = context;
    if(owner->selection_stats)
        promql_provider_count(owner, &owner->selection_stats->cursors_opened, 1);
    return NETDATA_PROMQL_OK;
}

static uint32_t cursor_open(void *context, void *handle, netdata_promql_bounds_t bounds,
                             const netdata_promql_callback_control_t *control, netdata_promql_cursor_open_t *out,
                             netdata_promql_bytes_t *error) {
    uint32_t capacity = PROMQL_STORAGE_PAGE_SAMPLES;
#ifdef NETDATA_PROMQL_QUALIFICATION
    PROMQL_PROVIDER_QUERY *query = ((PROMQL_SERIES *)handle)->physical->query;
    bool independent = query->context->compact_cursor_batches && query->forward_step_ms <= 0;
    // Keep one large independent batch for a full scan. Other live cursors own smaller views.
    if(independent && query->full_size_cursor) capacity = PROMQL_CONCURRENT_CURSOR_SAMPLES;
#endif
    uint32_t status = open_sample_cursor(context, handle, bounds, control, out, error, NULL, capacity);
#ifdef NETDATA_PROMQL_QUALIFICATION
    if(status == NETDATA_PROMQL_OK && independent && !query->full_size_cursor)
        query->full_size_cursor = out->handle;
#endif
    return status;
}

static void record_reader_work(PROMQL_PROVIDER_CONTEXT *owner, RRDENG_READER_WORK work) {
    PROMQL_SELECTION_STATS *s = owner->selection_stats;
    promql_provider_count(owner, &s->cache_lookups, work.main_lookups);
    promql_provider_count(owner, &s->acquired_pages, work.pages);
    promql_provider_count(owner, &s->replay_points, work.replay_points);
    promql_provider_count(owner, &s->codec_prefix, work.codec_prefix);
    promql_provider_count(owner, &s->counter_prefix, work.counter_prefix);
}

static void close_reader(PROMQL_CURSOR *cursor, const RRDENG_READ_OPERATION *operation) {
    PROMQL_PROVIDER_CONTEXT *owner = cursor->physical->query->context;
    if(cursor->reader && owner->selection_stats)
        record_reader_work(owner, rrdeng_reader_work(cursor->reader));
    rrdeng_reader_close(cursor->reader, operation);
    cursor->reader = NULL;
}

static void cursor_release(PROMQL_CURSOR *cursor) {
#ifdef NETDATA_PROMQL_QUALIFICATION
    PROMQL_PROVIDER_QUERY *query = cursor->physical->query;
    PROMQL_PROVIDER_CONTEXT *owner = query->context;
    if(query->forward_step_ms && owner->trace_transaction[0]) {
        char metric[UUID_STR_LEN];
        uuid_unparse_lower(cursor->physical->uuid, metric);
        owner->trace_streams++;
        promql_qualification_record("PROMQL_FORWARD {\"transaction\":\"%s\",\"host\":\"%s\",\"metric\":\"%s\","
            "\"start\":%" PRId64 ",\"end\":%" PRId64 ",\"first\":%" PRId64 ",\"last\":%" PRId64
            ",\"positions\":%" PRIu64 ",\"ordered\":%s}\n",
            owner->trace_transaction, cursor->physical->host->host->machine_guid, metric,
            cursor->bounds.start_ms, cursor->bounds.end_ms, cursor->traced_first, cursor->traced_last,
            cursor->traced_positions, cursor->repeated_position ? "false" : "true");
    }
#endif
    close_reader(cursor, NULL);
    promql_physical_release(cursor->physical);
}

static void cursor_close(void *context __maybe_unused, void *handle,
                         const netdata_promql_accounting_context_t *account __maybe_unused) {
    PROMQL_CURSOR *cursor = handle;
    PROMQL_PROVIDER_QUERY *query = cursor->physical->query;
    if(cursor->samples && cursor->samples == query->forward_batch) query->forward_batch_in_use = false;
#ifdef NETDATA_PROMQL_QUALIFICATION
    if(cursor->separate_samples) freez(cursor->samples);
    if(cursor == query->full_size_cursor) query->full_size_cursor = NULL;
#endif
    cursor_release(cursor);
    promql_free(cursor);
}

static uint32_t cursor_seek(void *context __maybe_unused, void *handle, int64_t timestamp,
                             const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    return cursor_restore(cursor, promql_ceil_seconds(timestamp), &frame, error);
}

uint32_t promql_storage_error(PROMQL_PROVIDER_CONTEXT *context, const PROMQL_READ_FRAME *frame,
                              RRDENG_READ_ERROR failure, netdata_promql_bytes_t *error) {
    if(failure.code == RRDENG_READ_CANCELLED && frame->interrupted != NETDATA_PROMQL_OK)
        return frame->interrupted;
    static const char *const causes[] = {"unknown", "cancelled", "I/O", "extent", "checksum", "decompression",
                                         "descriptor", "payload", "expired retention", "allocation accounting"};
    const char *cause = (unsigned)failure.code < sizeof(causes) / sizeof(causes[0]) ? causes[failure.code] : "unknown";
    snprintfz(context->error, sizeof(context->error) - 1, "dbengine %s error (file %u, block %u, slot %u, errno %d)",
              cause, failure.file, failure.block, failure.slot, failure.system_errno);
    *error = promql_bytes(context->error);
    return NETDATA_PROMQL_PROVIDER_ERROR;
}

static uint32_t reader_error(PROMQL_CURSOR *cursor, PROMQL_READ_FRAME *frame, RRDENG_READ_ERROR failure,
                             netdata_promql_bytes_t *error) {
    cursor->error_status = promql_storage_error(cursor->physical->query->context, frame, failure, error);
    return cursor->error_status;
}

static bool checkpoint_add(PROMQL_CURSOR *cursor, PROMQL_READ_FRAME *frame, int *cause) {
    // Another cursor may replace the shared recent prefix before this one reads its page.
    if(cursor->recent_start == cursor->next) {
        *cause = promql_read_poll(frame) ? 0 : ECANCELED;
        return *cause == 0;
    }
    PROMQL_PHYSICAL *physical = cursor->physical;
    PROMQL_CHECKPOINT checkpoint = {.next = (int64_t)cursor->next,
                                    .counter_bits = netdata_promql_double_bits(cursor->counter)};
    return promql_checkpoints_append(&physical->checkpoints, &physical->query->checkpoints,
                                      physical->query->context->backing_directory, checkpoint, frame, cause);
}

static netdata_promql_sample_t sample(time_t timestamp, uint64_t bits) {
    return (netdata_promql_sample_t){.time_ms = (int64_t)timestamp * 1000,
        .value = {.kind = NETDATA_PROMQL_VALUE_FLOAT, .payload.float_bits = bits}};
}

#ifdef NETDATA_PROMQL_QUALIFICATION
// The query and the cursor share the usual bounded delivery batch. DBengine owns all retained raw pages.
static uint32_t window_open(void *handle, const PROMQL_GROUP_MEMBER *member,
                            const netdata_promql_callback_control_t *control, netdata_promql_cursor_open_t *out,
                            netdata_promql_bytes_t *error) {
    PROMQL_PROVIDER_QUERY *query = handle;
    const PROMQL_SERIES *series = member->series;
    if(!series || series->physical->query != query)
        return promql_provider_error(query->context, "invalid retained-window series", error);
    const PROMQL_PHYSICAL *p = series->physical;
    if(p->incremental || p->span_count != 1 || p->spans[0].tier != 0) return NETDATA_PROMQL_END;
    if(!out) return NETDATA_PROMQL_OK; // Check the frozen roster before emitting any series.
    return open_sample_cursor(query->context, (void *)series, member->bounds, control, out, error, NULL,
                              PROMQL_STORAGE_PAGE_SAMPLES);
}

typedef struct {
    PROMQL_CURSOR *cursor;
    size_t count;
} WINDOW_BATCH;

static bool window_point(void *context, const STORAGE_POINT *point) {
    WINDOW_BATCH *batch = context;
    double value = point->count ? (double)point->sum / point->count : NAN;
    uint64_t bits = isnan(point->sum) ? PROMQL_STALE_BITS : netdata_promql_double_bits(value);
    batch->cursor->samples[batch->count++] = sample(point->end_time_s, bits);
    return batch->count < batch->cursor->sample_capacity;
}

static uint32_t window_next(void *handle, netdata_promql_bounds_t bounds, int64_t resume_ms,
                            int64_t keep_from_ms, bool replay,
                            const netdata_promql_callback_control_t *control, netdata_promql_page_t *out,
                            netdata_promql_bytes_t *error) {
    PROMQL_CURSOR *cursor = handle;
    PROMQL_PHYSICAL *p = cursor->physical;
    PROMQL_PROVIDER_CONTEXT *owner = p->query->context;
    PROMQL_READ_FRAME frame;
    RRDENG_READ_OPERATION op = promql_read_operation(&frame, control);
    *out = (netdata_promql_page_t){0};
    if(!promql_read_poll(&frame)) return frame.interrupted;
    if(cursor->error_status) return cursor->error_status;
    if(!rrdeng_read_promise_valid(&p->promises[0]))
        return reader_error(cursor, &frame, (RRDENG_READ_ERROR){.code = RRDENG_READ_EXPIRED}, error);
    const time_t first = MAX(p->spans[0].first, cursor->wanted);
    const time_t last = MIN(p->spans[0].last, cursor->last);
    int64_t keep = MAX((int64_t)first, promql_ceil_seconds(keep_from_ms));
    int64_t at = MAX((int64_t)first, promql_ceil_seconds(MAX(bounds.start_ms, resume_ms)));
    int64_t end = MIN((int64_t)last, promql_floor_seconds(bounds.end_ms));
    if(cursor->ended || at > end) return NETDATA_PROMQL_END;
    if(at < keep || (replay && (!cursor->reader || cursor->page.last < end)))
        return promql_provider_error(owner, "sample window outside retained input", error);
    RRDENG_READ_ERROR failure = {0};
    if(!cursor->reader) {
        if(!rrdeng_reader_open(p->metrics[0], &p->promises[0], first, last, &op, &cursor->reader, &failure))
            return reader_error(cursor, &frame, failure, error);
        cursor->reader_span = 0;
        if(owner->selection_stats) promql_provider_count(owner, &owner->selection_stats->readers_opened, 1);
    }
    RRDENG_READER_WORK initial = rrdeng_reader_work(cursor->reader);
    if(!replay) rrdeng_reader_window_trim(cursor->reader, keep);
    while(cursor->page.last < end) {
        RRDENG_DEMAND_PAGE page;
        RRDENG_DEMAND_STATUS status = rrdeng_reader_window_next(cursor->reader, keep, &op, &page, &failure);
        if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, &frame, failure, error);
        if(status == RRDENG_DEMAND_READY) promql_provider_count(owner, &owner->storage_pages[0], 1);
        cursor->page.last = status == RRDENG_DEMAND_END ? last : MIN(last, page.last);
    }
    WINDOW_BATCH batch = {.cursor = cursor};
    RRDENG_READER_WORK before = rrdeng_reader_work(cursor->reader);
    if(!rrdeng_reader_window_visit(cursor->reader, at, end, window_point, &batch, &op, &failure))
        return reader_error(cursor, &frame, failure, error);
    RRDENG_READER_WORK after = rrdeng_reader_work(cursor->reader);
    const RRDENG_READER_WORK *baseline = replay ? &initial : &before;
    if(baseline->pages != after.pages || baseline->main_lookups != after.main_lookups)
        return promql_provider_error(owner, "retained window reacquired storage during replay", error);
    if(!batch.count) return NETDATA_PROMQL_END;
    promql_provider_count(owner, &owner->storage_points[0], batch.count);
    if(owner->trace_transaction[0]) {
        char metric[UUID_STR_LEN];
        uuid_unparse_lower(p->uuid, metric);
        promql_qualification_record("PROMQL_WINDOW_VISIT {\"transaction\":\"%s\",\"metric\":\"%s\","
            "\"start\":%" PRId64 ",\"end\":%" PRId64 ",\"resume\":%" PRId64
            ",\"keep\":%" PRId64 ",\"replay\":%s,\"acquired\":%" PRIu64 ",\"lookups\":%" PRIu64
            ",\"points\":%zu,\"prefix\":%" PRIu64 "}\n",
            owner->trace_transaction, metric, bounds.start_ms, bounds.end_ms, resume_ms,
            keep_from_ms, replay ? "true" : "false", after.pages - initial.pages, after.main_lookups - initial.main_lookups,
            batch.count, after.codec_prefix - before.codec_prefix);
        for(size_t i = 0; i < batch.count; i++) {
            int64_t t = cursor->samples[i].time_ms;
            if(cursor->traced_positions && t <= cursor->traced_last) continue;
            if(!cursor->traced_positions) cursor->traced_first = t;
            cursor->traced_last = t;
            cursor->traced_positions++;
        }
    }
    out->samples = (netdata_promql_samples_t){cursor->samples, batch.count};
    return NETDATA_PROMQL_OK;
}

static uint32_t window_release(void *handle, int64_t through_ms, const netdata_promql_callback_control_t *control,
                               netdata_promql_bytes_t *error) {
    PROMQL_CURSOR *cursor = handle;
    PROMQL_READ_FRAME frame;
    RRDENG_READ_OPERATION op = promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    if(cursor->error_status) return cursor->error_status;
    if(!rrdeng_read_promise_valid(&cursor->physical->promises[0]))
        return reader_error(cursor, &frame, (RRDENG_READ_ERROR){.code = RRDENG_READ_EXPIRED}, error);
    // An inclusive release at an exact second also releases that second.
    int64_t keep = promql_floor_seconds(through_ms) + 1;
    if(cursor->reader) {
        time_t last = MIN(cursor->last, cursor->physical->spans[0].last);
        if(keep > last) close_reader(cursor, &op);
        else rrdeng_reader_window_trim(cursor->reader, (time_t)MAX(keep, INT64_C(1)));
    }
    PROMQL_PROVIDER_CONTEXT *owner = cursor->physical->query->context;
    if(owner->trace_transaction[0]) {
        char metric[UUID_STR_LEN];
        uuid_unparse_lower(cursor->physical->uuid, metric);
        promql_qualification_record("PROMQL_WINDOW_RELEASE {\"transaction\":\"%s\",\"metric\":\"%s\","
            "\"through\":%" PRId64 ",\"keepSecond\":%" PRId64 "}\n", owner->trace_transaction, metric, through_ms, keep);
    }
    return NETDATA_PROMQL_OK;
}

static const PROMQL_WINDOW_CALLBACKS window_callbacks = {.open = window_open, .next = window_next, .release = window_release};
#endif

// Advance the delivery interval without seeking backwards. Counters still fold any intervening history.
static void forward_interval(PROMQL_CURSOR *cursor, time_t timestamp) {
    PROMQL_PROVIDER_QUERY *query = cursor->physical->query;
    if(query->forward_step_ms <= query->forward_window_ms || timestamp > cursor->last) return;
    int64_t ms = (int64_t)timestamp * 1000;
    if(ms > cursor->window_end_ms) {
        int64_t delta = ms - cursor->window_end_ms;
        int64_t steps = 1 + (delta - 1) / query->forward_step_ms;
        cursor->window_end_ms += steps * query->forward_step_ms;
        cursor->wanted = (time_t)MAX(INT64_C(1), promql_ceil_seconds(
            cursor->window_end_ms - query->forward_window_ms + 1));
    }
    // A tier transition can put next before the start of the already selected window.
    if(!cursor->physical->incremental) cursor->next = MAX(cursor->next, cursor->wanted);
}

// A valued coarse boundary owns its complete interval. Missing or empty slots leave the fine input intact.
static bool counter_boundary_at(const PROMQL_CURSOR *cursor, uint32_t span, time_t *timestamp) {
    if(!span || span == cursor->checked_boundary) return false;
    const RRDENG_READ_TIER_SPAN *old = &cursor->physical->spans[span - 1];
    if(!old->counter_boundary_s) return false;
    *timestamp = old->last + old->counter_boundary_s;
    return cursor->next <= *timestamp;
}

static uint32_t cursor_batch(void *context __maybe_unused, void *handle,
                             const netdata_promql_callback_control_t *control, netdata_promql_page_t *out,
                             netdata_promql_resources_t *observations, netdata_promql_bytes_t *error, const RRDENG_GROUP_PAGE *input) {
    *out = (netdata_promql_page_t){0};
    *observations = (netdata_promql_resources_t){0};
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    if(cursor->ended) return NETDATA_PROMQL_END;
    PROMQL_PHYSICAL *physical = cursor->physical;
    PROMQL_PROVIDER_CONTEXT *owner = physical->query->context;
    PROMQL_READ_FRAME frame;
    RRDENG_READ_OPERATION operation = promql_read_operation(&frame, control);
#ifdef NETDATA_PROMQL_QUALIFICATION
    // Fixed source clocks open all handles before they visit any of them.
    if(!cursor->samples) {
        if(!promql_read_poll(&frame)) { cursor->error_status = frame.interrupted; return frame.interrupted; }
        cursor->samples = promql_attach_buffer(cursor, sizeof(*cursor->samples) * cursor->sample_capacity);
        if(!cursor->samples) {
            cursor->error_status = promql_provider_error(owner, "cannot account bounded sample cursor", error);
            return cursor->error_status;
        }
    }
#endif
    size_t count = 0;
    PROMQL_CHECKPOINT recent = {0};
    bool remember = false;
    while(!cursor->ended && count < cursor->sample_capacity && cursor->next <= cursor->last) {
        if(!promql_read_poll(&frame)) { cursor->error_status = frame.interrupted; return frame.interrupted; }
        if(input && cursor->next > input->last) break;
        if(physical->query->forward_step_ms) forward_interval(cursor, cursor->next);
        uint32_t span_index = 0;
        while(span_index < physical->span_count && physical->spans[span_index].last < cursor->next) span_index++;
        if(span_index == physical->span_count) break;
        time_t read_at = cursor->next;
        bool boundary = counter_boundary_at(cursor, span_index, &read_at);
        if(boundary) {
            cursor->checked_boundary = span_index;
            span_index--;
        }
        RRDENG_READ_TIER_SPAN span = physical->spans[span_index];
        if(!boundary) {
            cursor->next = MAX(cursor->next, span.first);
            if(cursor->next > cursor->last) break;
            read_at = cursor->next;
        }
        time_t reader_last = span.last + span.counter_boundary_s;
        RRDENG_READ_ERROR failure;
        if(cursor->reader_span != span_index) {
            close_reader(cursor, &operation);
            cursor->page = (RRDENG_DEMAND_PAGE){0};
            time_t first = physical->query->forward_step_ms ? read_at : span.first;
            if(!rrdeng_reader_open(physical->metrics[span.tier], &physical->promises[span.tier], first, reader_last,
                                   &operation, &cursor->reader, &failure))
                return reader_error(cursor, &frame, failure, error);
            cursor->reader_span = span_index;
            if(owner->selection_stats)
                promql_provider_count(owner, &owner->selection_stats->readers_opened, 1);
        }
        RRDENG_DEMAND_PAGE page;
        RRDENG_DEMAND_STATUS status;
        if(input) {
            page = input->page;
            status = page.data ? RRDENG_DEMAND_READY : RRDENG_DEMAND_GAP;
        }
        else if(physical->query->forward_step_ms > 0 &&
           physical->query->forward_step_ms <= physical->query->forward_window_ms) {
            if(cursor->page.data && read_at >= cursor->page.first && read_at <= cursor->page.last) {
                page = cursor->page;
                status = RRDENG_DEMAND_READY;
            }
            else {
                do {
                    status = rrdeng_reader_window_next(cursor->reader, read_at, &operation, &page, &failure);
                } while(boundary && (status == RRDENG_DEMAND_READY || status == RRDENG_DEMAND_GAP) && page.last < read_at);
            }
        }
        else status = rrdeng_reader_acquire(cursor->reader, read_at, &operation, &page, &failure);
        if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, &frame, failure, error);
        if(boundary && status != RRDENG_DEMAND_READY) continue;
        if(status == RRDENG_DEMAND_END) { cursor_advance(cursor, span.last, 1); continue; }
        if(status == RRDENG_DEMAND_GAP) {
            // Emit the first missing endpoint on the next page's grid, as for a stored empty slot.
            time_t duration = page.last - page.first + 1;
            if(page.cadence && duration >= (time_t)page.cadence) {
                time_t marker = MAX(page.first + duration % page.cadence, cursor->wanted);
                if(marker <= MIN(MIN(page.last, span.last), cursor->last))
                    cursor->samples[count++] = sample(marker, PROMQL_STALE_BITS);
            }
            cursor_advance(cursor, MIN(page.last, span.last), 1);
            continue;
        }
        bool new_page = cursor->page.data != page.data || cursor->page.first != page.first;
        cursor->page = page;
        if(new_page) promql_provider_count(owner, &owner->storage_pages[span.tier], 1);
        uint32_t position = read_at > page.first ?
            (uint32_t)(((uint64_t)(read_at - page.first) + page.cadence - 1) / page.cadence) : 0;
        STORAGE_POINT boundary_point = STORAGE_POINT_UNSET;
        if(boundary) {
            if(position >= page.entries || page.cadence != physical->promises[span.tier].cadence ||
               page.first + (time_t)position * page.cadence != read_at) continue;
            if(!rrdeng_reader_point(cursor->reader, position, &boundary_point, &operation, &failure))
                return reader_error(cursor, &frame, failure, error);
            promql_provider_count(owner, &owner->storage_points[span.tier], 1);
            if(isnan(boundary_point.sum)) continue;
            // A shortened logical cursor sees the same series as the full query, truncated to its own end.
            if(read_at > cursor->last) { cursor->ended = true; break; }
            span.last = read_at;
        }
        if(position >= page.entries) { cursor_advance(cursor, MIN(page.last, span.last), 1); continue; }
        cursor->next = page.first + (time_t)position * page.cadence;
        if(cursor->next > span.last) { cursor_advance(cursor, span.last, 1); continue; }
        if(physical->incremental && !cursor->projection_started) {
            bool native_counter = rrdeng_page_type_is_counter(pgd_type(page.data));
#ifdef NETDATA_PROMQL_QUALIFICATION
            bool trace_basis = owner->trace_transaction[0] && !physical->basis_selected;
#endif
            physical->anchored = native_counter;
            physical->basis_selected = true;
            cursor->counter = 0.0;
            if(native_counter) {
                if(!rrdeng_reader_counter_before(cursor->reader, position, &cursor->counter, &operation, &failure))
                    return reader_error(cursor, &frame, failure, error);
                if(position) promql_provider_count(owner, &owner->storage_points[span.tier], 1);
            }
            cursor->projection_started = true;
#ifdef NETDATA_PROMQL_QUALIFICATION
            if(trace_basis) {
                char metric[UUID_STR_LEN];
                uuid_unparse_lower(physical->uuid, metric);
                owner->trace_basis_events++;
                promql_qualification_record("PROMQL_BASIS {\"transaction\":\"%s\",\"host\":\"%s\",\"metric\":\"%s\","
                    "\"tier\":%u,\"first\":%" PRId64 ",\"anchored\":%s,\"bits\":\"%016" PRIx64 "\"}\n",
                    owner->trace_transaction, physical->host->host->machine_guid, metric, span.tier,
                    (int64_t)cursor->next, native_counter ? "true" : "false", netdata_promql_double_bits(cursor->counter));
            }
#endif
        }
        if(!physical->query->forward_step_ms && physical->incremental && (new_page || !physical->checkpoints)) {
            int cause;
            if(!checkpoint_add(cursor, &frame, &cause)) {
                cursor->error_status = temporary_failure(owner, &frame, cause, error);
                return cursor->error_status;
            }
        }
        for(; !cursor->ended && position < page.entries && count < cursor->sample_capacity; position++) {
            time_t timestamp = page.first + (time_t)position * page.cadence;
            if(timestamp > span.last || timestamp > cursor->last) {
                cursor_advance(cursor, MIN(span.last, cursor->last), 1);
                break;
            }
            if(physical->query->forward_step_ms > physical->query->forward_window_ms &&
               (int64_t)timestamp * 1000 > cursor->window_end_ms) {
                forward_interval(cursor, timestamp);
                if(cursor->next > timestamp) break;
            }
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            // The batch loop polls before each page acquisition; this loop reads at most one page.
            if(boundary) point = boundary_point;
            else {
                if(!rrdeng_reader_point(cursor->reader, position, &point, NULL, &failure))
                    return reader_error(cursor, &frame, failure, error);
                promql_provider_count(owner, &owner->storage_points[span.tier], 1);
            }
            double value;
            if(physical->incremental) {
                if(!physical->query->forward_step_ms && !remember && timestamp >= cursor->wanted) {
                    recent = (PROMQL_CHECKPOINT){.next = (int64_t)timestamp,
                        .counter_bits = netdata_promql_double_bits(cursor->counter)};
                    remember = true;
                }
                bool native_counter = rrdeng_page_type_is_counter(pgd_type(page.data));
                bool positive = native_counter || owner->absolute;
                bool valid = native_counter ? storage_counter_fold(&cursor->counter, &point, positive) :
                                                 storage_counter_fold_legacy(&cursor->counter, &point, positive);
                promql_provider_count(owner, &owner->reconstruction_points, 1);
                if(!valid) return reader_error(cursor, &frame,
                    (RRDENG_READ_ERROR){.code = RRDENG_READ_PAYLOAD, .slot = position}, error);
                value = cursor->counter;
            }
            else value = point.count ? (double)point.sum / point.count : NAN;
            // The following page or tier can have a finer cadence than this page.
            cursor_advance(cursor, timestamp, 1);
            if(timestamp >= cursor->wanted)
                cursor->samples[count++] = sample(timestamp, isnan(point.sum) ? PROMQL_STALE_BITS : netdata_promql_double_bits(value));
        }
        if(!cursor->ended) {
            if(position == page.entries) cursor_advance(cursor, page.last, 1);
            else if(cursor->next > span.last) cursor_advance(cursor, span.last, 1);
        }
        if(count) break;
    }
    if(!count) {
        if(!input) cursor->ended = true;
        return NETDATA_PROMQL_END;
    }
    // A later point can fail after a prefix was decoded; publish only complete batches.
    if(remember) promql_checkpoints_remember(physical->checkpoints, recent);
    cursor->recent_start = 0;
#ifdef NETDATA_PROMQL_QUALIFICATION
    if(physical->query->forward_step_ms && owner->trace_transaction[0]) {
        for(size_t i = 0; i < count; i++) {
            int64_t t = cursor->samples[i].time_ms;
            if(!cursor->traced_positions) cursor->traced_first = t;
            else if(t <= cursor->traced_last) cursor->repeated_position = true;
            cursor->traced_last = t;
            cursor->traced_positions++;
        }
    }
#endif
    out->samples = (netdata_promql_samples_t){cursor->samples, count};
    return NETDATA_PROMQL_OK;
}

static uint32_t cursor_next(void *context __maybe_unused, void *handle,
                             const netdata_promql_callback_control_t *control, netdata_promql_page_t *out,
                             netdata_promql_resources_t *observations, netdata_promql_bytes_t *error) {
    return cursor_batch(context, handle, control, out, observations, error, NULL);
}

typedef struct {
    PROMQL_PROVIDER_QUERY *query;
    RRDENG_READ_GROUP *readers;
    RRDENG_GROUP_PAGE current;
    bool have_page;
    size_t count, initial_member;
    PROMQL_CURSOR cursors[];
} PROMQL_GROUP;

static void group_close(void *context __maybe_unused, void *handle,
                        const netdata_promql_accounting_context_t *account __maybe_unused) {
    PROMQL_GROUP *group = handle;
    if(group->readers) {
        PROMQL_PROVIDER_CONTEXT *owner = group->query->context;
        if(owner->selection_stats)
            for(size_t i = 0; i < group->count; i++)
                record_reader_work(owner, rrdeng_read_group_member_work(group->readers, i));
#ifdef NETDATA_PROMQL_QUALIFICATION
        if(owner->trace_transaction[0]) {
            RRDENG_GROUP_WORK work = rrdeng_read_group_work(group->readers);
            promql_qualification_record("PROMQL_GROUP {\"transaction\":\"%s\",\"members\":%zu,"
                "\"extentCommands\":%" PRIu64 ",\"diskPages\":%" PRIu64 ",\"largestBatch\":%" PRIu64 ",\"decompressions\":%" PRIu64 ",\"compressedBytes\":%" PRIu64
                ",\"fileReads\":%" PRIu64 ",\"readBytes\":%" PRIu64 ",\"aheadSearches\":%" PRIu64
                ",\"aheadSelected\":%" PRIu64 ",\"aheadInserted\":%" PRIu64 ",\"aheadCacheBytes\":%" PRIu64 "}\n",
                owner->trace_transaction, group->count, work.extents_submitted, work.pages_submitted, work.largest_batch,
                work.decompressions, work.compressed_bytes, work.file_reads, work.read_bytes,
                work.ahead_searches, work.ahead_selected, work.ahead_inserted, work.ahead_cache_bytes);
        }
#endif
        rrdeng_read_group_close(group->readers, NULL);
    }
    for(size_t i = 0; i < group->count; i++)
        cursor_release(&group->cursors[i]);
    group->query->forward_batch_in_use = false;
    promql_free(group);
}

static uint32_t group_open(void *handle, const PROMQL_GROUP_MEMBER *members, size_t count,
                           const netdata_promql_callback_control_t *control, netdata_promql_cursor_open_t *out,
                           netdata_promql_bytes_t *error) {
    PROMQL_PROVIDER_QUERY *query = handle;
    PROMQL_PROVIDER_CONTEXT *owner = query->context;
    PROMQL_READ_FRAME frame;
    RRDENG_READ_OPERATION op = promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    // Tier handoffs and sparse step schedules still use the ordinary forward cursor.
    if(count < 2 || query->forward_batch_in_use || query->forward_step_ms <= 0 || query->forward_step_ms > query->forward_window_ms)
        return NETDATA_PROMQL_END;
    for(size_t i = 0; i < count; i++) {
        const PROMQL_PHYSICAL *p = ((const PROMQL_SERIES *)members[i].series)->physical;
        if(!promql_read_poll(&frame)) return frame.interrupted;
        if(p->query != query || p->span_count != 1 || p->spans[0].counter_boundary_s)
            return NETDATA_PROMQL_END;
    }
    if(count > (SIZE_MAX - sizeof(PROMQL_GROUP)) / sizeof(PROMQL_CURSOR) || count > SIZE_MAX / sizeof(RRDENG_GROUP_RANGE))
        return promql_provider_error(owner, "metric group size overflow", error);
    PROMQL_GROUP *group = promql_malloc(frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD,
                                        sizeof(*group) + count * sizeof(*group->cursors));
    if(!group) return promql_provider_error(owner, "cannot account metric group", error);
    group->query = query;
    uint32_t status = NETDATA_PROMQL_OK;
    RRDENG_GROUP_RANGE *ranges = promql_malloc(frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, count * sizeof(*ranges));
    if(!ranges) status = promql_provider_error(owner, "cannot account metric ranges", error);
    for(size_t i = 0; i < count && status == NETDATA_PROMQL_OK; i++) {
        netdata_promql_cursor_open_t opened;
        PROMQL_CURSOR *cursor = &group->cursors[i];
        status = open_sample_cursor(owner, (void *)members[i].series, members[i].bounds, control, &opened, error, cursor,
                                    PROMQL_STORAGE_PAGE_SAMPLES);
        if(status != NETDATA_PROMQL_OK) break;
        group->count++;
        PROMQL_PHYSICAL *p = cursor->physical;
        RRDENG_READ_TIER_SPAN span = p->spans[0];
        cursor->reader_span = 0;
        ranges[i] = (RRDENG_GROUP_RANGE){p->metrics[span.tier], &p->promises[span.tier],
            MAX(cursor->next, span.first), MIN(cursor->last, span.last)};
    }
    if(status == NETDATA_PROMQL_OK) {
        RRDENG_READ_ERROR failure;
        if(!rrdeng_read_group_open(ranges, count, &op, &group->readers, &failure))
            status = promql_storage_error(owner, &frame, failure, error);
    }
    if(ranges) promql_free(ranges);
    if(status != NETDATA_PROMQL_OK) {
        group_close(owner, group, frame.account);
        return status;
    }
    query->forward_batch_in_use = true;
    if(owner->selection_stats) promql_provider_count(owner, &owner->selection_stats->readers_opened, count);
    *out = (netdata_promql_cursor_open_t){group, PROMQL_STORAGE_PAGE_SAMPLES};
    return NETDATA_PROMQL_OK;
}

static uint32_t group_next(void *handle, const netdata_promql_callback_control_t *control, size_t *member,
                           uint32_t *interval, int64_t *through_ms, netdata_promql_page_t *out, netdata_promql_bytes_t *error) {
    PROMQL_GROUP *group = handle;
    PROMQL_PROVIDER_CONTEXT *owner = group->query->context;
    PROMQL_READ_FRAME frame;
    RRDENG_READ_OPERATION op = promql_read_operation(&frame, control);
    // Announce a late series' empty prefix before its first page reaches the storage time front.
    while(group->initial_member < group->count) {
        if(!promql_read_poll(&frame)) return frame.interrupted;
        size_t i = group->initial_member++;
        PROMQL_CURSOR *cursor = &group->cursors[i];
        const RRDENG_READ_TIER_SPAN *span = &cursor->physical->spans[0];
        time_t first = MAX(span->first, cursor->physical->promises[span->tier].first);
        if(first > promql_floor_seconds(group->query->forward_first_ms)) {
            *member = i;
            *interval = 0;
            *out = (netdata_promql_page_t){0};
            *through_ms = first > promql_floor_seconds(cursor->bounds.end_ms) ? cursor->bounds.end_ms : (int64_t)first * 1000 - 1;
            return NETDATA_PROMQL_OK;
        }
    }
    if(!group->have_page) {
        RRDENG_READ_ERROR failure;
        RRDENG_DEMAND_STATUS status = rrdeng_read_group_next(group->readers, &op, &group->current, &failure);
        if(status == RRDENG_DEMAND_END) return NETDATA_PROMQL_END;
        if(status == RRDENG_DEMAND_ERROR) return promql_storage_error(owner, &frame, failure, error);
        group->have_page = true;
    }
    RRDENG_GROUP_PAGE *page = &group->current;
    PROMQL_CURSOR *cursor = &group->cursors[page->member];
    *member = page->member;
    if(page->member_end && !page->page.data && !page->page.cadence) {
        *out = (netdata_promql_page_t){0};
        *interval = 0;
        *through_ms = INT64_MAX;
        group->have_page = false;
        return NETDATA_PROMQL_OK;
    }
    cursor->next = MAX(cursor->next, page->first);
    cursor->reader = page->reader;
    netdata_promql_resources_t observed;
    uint32_t status = cursor_batch(owner, cursor, control, out, &observed, error, page);
    // Borrow the reader from the group only for this batch.
    cursor->reader = NULL;
    *interval = selector_page_interval(cursor);
    if(cursor->ended || cursor->next > page->last || status == NETDATA_PROMQL_END) {
        group->have_page = false;
        cursor->page = (RRDENG_DEMAND_PAGE){0};
    }
    // Stored samples have whole-second timestamps. An empty delivery can close group ticks too.
    *through_ms = !group->have_page && page->member_end ? INT64_MAX :
        (int64_t)(group->have_page ? cursor->next - 1 : page->last) * 1000;
    return status == NETDATA_PROMQL_END ? NETDATA_PROMQL_OK : status;
}

static const PROMQL_GROUP_CALLBACKS group_callbacks = {group_open, group_next, group_close};

static uint32_t temporary_failure(PROMQL_PROVIDER_CONTEXT *context, PROMQL_READ_FRAME *frame, int cause,
                                   netdata_promql_bytes_t *error) {
    if(cause == ECANCELED && frame->interrupted != NETDATA_PROMQL_OK) return frame->interrupted;
    snprintfz(context->error, sizeof(context->error) - 1, "PromQL temporary backing: %s", strerror(cause));
    *error = promql_bytes(context->error);
    return NETDATA_PROMQL_PROVIDER_ERROR;
}

static uint32_t temporary_create(void *context, void *query __maybe_unused, uint64_t values,
                                  const netdata_promql_callback_control_t *control, void **out,
                                  netdata_promql_bytes_t *error) {
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    if(values > UINT64_MAX / sizeof(uint64_t)) return temporary_failure(context, &frame, EOVERFLOW, error);
    int cause;
    PROMQL_FILE *file = promql_file_open(((PROMQL_PROVIDER_CONTEXT *)context)->backing_directory,
                                        frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, &cause);
    if(!file) return temporary_failure(context, &frame, cause, error);
    if(!promql_file_size(file, values * sizeof(uint64_t), &cause)) {
        promql_file_close(file);
        return temporary_failure(context, &frame, cause, error);
    }
    *out = file;
    return NETDATA_PROMQL_OK;
}

static uint32_t temporary_read(void *context, void *handle, uint64_t offset, uint64_t *data, uint64_t values,
                                const netdata_promql_callback_control_t *control, uint64_t *transferred,
                                netdata_promql_bytes_t *error) {
    *transferred = 0;
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(offset > UINT64_MAX / sizeof(uint64_t) || values > SIZE_MAX / sizeof(uint64_t))
        return temporary_failure(context, &frame, EOVERFLOW, error);
    int cause;
    if(!promql_file_read(handle, offset * sizeof(uint64_t), data, (size_t)values * sizeof(uint64_t), &frame, &cause))
        return temporary_failure(context, &frame, cause, error);
    *transferred = values;
    return NETDATA_PROMQL_OK;
}

static uint32_t temporary_write(void *context, void *handle, uint64_t offset, const uint64_t *data, uint64_t values,
                                 const netdata_promql_callback_control_t *control, uint64_t *transferred,
                                 netdata_promql_bytes_t *error) {
    *transferred = 0;
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(offset > UINT64_MAX / sizeof(uint64_t) || values > SIZE_MAX / sizeof(uint64_t))
        return temporary_failure(context, &frame, EOVERFLOW, error);
    int cause;
    if(!promql_file_write(handle, offset * sizeof(uint64_t), data, (size_t)values * sizeof(uint64_t), &frame, &cause))
        return temporary_failure(context, &frame, cause, error);
    *transferred = values;
    return NETDATA_PROMQL_OK;
}

static void temporary_close(void *context __maybe_unused, void *handle,
                             const netdata_promql_accounting_context_t *account __maybe_unused) {
    promql_file_close(handle);
}

netdata_promql_provider_t promql_provider(PROMQL_PROVIDER_CONTEXT *context) {
    return (netdata_promql_provider_t){
        .header = {NETDATA_PROMQL_ABI_VERSION, sizeof(netdata_promql_provider_t)}, .context = context,
        .query_open = query_open, .query_close = query_close, .query_resources = resources,
        .selection_open = selection_open, .selection_close = selection_close, .selection_resources = resources,
        .selection_next = selection_next, .series_close = series_close, .series_resources = resources,
        .cursor_open = cursor_open, .cursor_close = cursor_close, .cursor_resources = resources,
        .cursor_seek = cursor_seek, .cursor_next = cursor_next,
        .temporary_create = temporary_create, .temporary_read = temporary_read, .temporary_write = temporary_write,
        .temporary_resources = resources, .temporary_close = temporary_close,
    };
}
