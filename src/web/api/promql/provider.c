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

#define PROMQL_STALE_BITS UINT64_C(0x7ff0000000000002)

typedef struct {
    RRDENG_READER *reader;
    RRDENG_DEMAND_PAGE page;
    uint32_t reader_span, checked_boundary;
    time_t next, wanted, last;
    double counter;
    int64_t window_until_ms;
    bool projection_started, ended, page_retained;
} PROMQL_PROJECTION;

typedef struct {
    RRDENG_READER *reader;
    RRDENG_READER_WORK flushed;
    bool replay_open;
} PROMQL_SPAN_STATE;

typedef struct {
    PROMQL_PHYSICAL *physical;
    netdata_promql_bounds_t bounds;
    PROMQL_SPAN_STATE *spans;
    PROMQL_PROJECTION forward, from, replay;
    int64_t from_ms, to_ms, pending_marker_ms;
    time_t pending_marker_next;
    bool replay_active, pending_marker;
    uint32_t pending_marker_interval;
    uint32_t error_status;
#ifdef NETDATA_PROMQL_QUALIFICATION
    uint64_t traced_positions;
    int64_t traced_first, traced_last;
    bool repeated_position;
#endif
} PROMQL_CURSOR;

static uint32_t temporary_failure(PROMQL_PROVIDER_CONTEXT *context, PROMQL_READ_FRAME *frame, int cause,
                                   netdata_promql_bytes_t *error);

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
    if(!cursor->error_status)
        cursor->error_status = promql_storage_error(cursor->physical->query->context, frame, failure, error);
    return cursor->error_status;
}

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

static netdata_promql_selector_span_t selector_span(void *handle) {
    const PROMQL_PHYSICAL *p = ((PROMQL_SERIES *)handle)->physical;
    uint32_t widest = 0;
    if(p->query->resolution.implicit_lookback_at) {
        for(uint32_t i = 0; i < p->span_count; i++) {
            uint32_t tier = p->spans[i].tier;
            if(tier) widest = MAX(widest, p->promises[tier].selector_interval);
        }
    }
    return (netdata_promql_selector_span_t){widest ? (int64_t)p->spans[0].first * 1000 : 0, (int64_t)widest * 1000};
}

static void query_close(void *context __maybe_unused, void *handle,
                         const netdata_promql_accounting_context_t *account __maybe_unused) {
    PROMQL_PROVIDER_QUERY *query = handle;
    internal_fatal(query->used || query->hosts, "PromQL query closed before its provider descendants");
    promql_free(query->physical);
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

static void projection_initialize(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection) {
    PROMQL_PHYSICAL *physical = cursor->physical;
    projection->last = (time_t)MAX(INT64_C(0),
        MIN(promql_floor_seconds(cursor->bounds.end_ms), (int64_t)physical->query->last));
    projection->reader_span = UINT32_MAX;
    projection->next = MIN(physical->query->first, physical->span_count ? physical->spans[0].first : 0);
    projection->wanted = MAX(promql_ceil_seconds(cursor->bounds.start_ms), INT64_C(1));
    if(!physical->incremental) projection->next = MAX(projection->next, projection->wanted);
    projection->ended = physical->query->empty || projection->wanted > projection->last;
    projection->page_retained = false;
}

static void cursor_advance(PROMQL_PROJECTION *projection, time_t timestamp, uint32_t increment) {
    if(nd_time_t_add_compare(timestamp, increment, projection->last) > 0) {
        projection->next = projection->last;
        projection->ended = true;
    }
    else projection->next = nd_time_t_add_saturating(timestamp, increment);
}

static uint32_t cursor_open(void *context, void *handle, netdata_promql_bounds_t bounds,
                            const netdata_promql_callback_control_t *control, netdata_promql_cursor_open_t *out,
                            netdata_promql_bytes_t *error) {
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    PROMQL_PHYSICAL *physical = ((PROMQL_SERIES *)handle)->physical;
    PROMQL_PROVIDER_CONTEXT *owner = context;
    PROMQL_CURSOR *cursor = promql_malloc(frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, sizeof(*cursor));
    if(!cursor) return promql_provider_error(owner, "cannot account point cursor", error);
    if(physical->span_count) {
        cursor->spans = promql_malloc(frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD,
                                      sizeof(*cursor->spans) * physical->span_count);
        if(!cursor->spans) {
            promql_free(cursor);
            return promql_provider_error(owner, "cannot account cursor spans", error);
        }
    }
    cursor->physical = physical;
    cursor->bounds = bounds;
    cursor->from_ms = bounds.start_ms;
    cursor->to_ms = bounds.start_ms;
    projection_initialize(cursor, &cursor->forward);
    cursor->from = cursor->forward;
    cursor->replay = cursor->forward;
    physical->references++;
    if(owner->selection_stats) promql_provider_count(owner, &owner->selection_stats->cursors_opened, 1);
    *out = (netdata_promql_cursor_open_t){.handle = cursor};
    return NETDATA_PROMQL_OK;
}

static void record_reader_work(PROMQL_PROVIDER_CONTEXT *owner, RRDENG_READER_WORK work) {
    PROMQL_SELECTION_STATS *s = owner->selection_stats;
    if(!s) return;
    promql_provider_count(owner, &s->cache_lookups, work.main_lookups);
    promql_provider_count(owner, &s->acquired_pages, work.pages);
    promql_provider_count(owner, &s->replay_points, work.replay_points);
    promql_provider_count(owner, &s->codec_prefix, work.codec_prefix);
    promql_provider_count(owner, &s->counter_prefix, work.counter_prefix);
}

static void flush_span_work(PROMQL_CURSOR *cursor, PROMQL_SPAN_STATE *span) {
    if(!span->reader) return;
    RRDENG_READER_WORK current = rrdeng_reader_work(span->reader);
    RRDENG_READER_WORK delta = {
        .main_lookups = current.main_lookups - span->flushed.main_lookups,
        .pages = current.pages - span->flushed.pages,
        .replay_points = current.replay_points - span->flushed.replay_points,
        .codec_prefix = current.codec_prefix - span->flushed.codec_prefix,
        .counter_prefix = current.counter_prefix - span->flushed.counter_prefix,
    };
    record_reader_work(cursor->physical->query->context, delta);
    span->flushed = current;
}

static void cursor_destroy(PROMQL_CURSOR *cursor) {
#ifdef NETDATA_PROMQL_QUALIFICATION
    PROMQL_PROVIDER_CONTEXT *owner = cursor->physical->query->context;
    if(owner->trace_transaction[0]) {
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
    for(uint32_t i = 0; i < cursor->physical->span_count; i++) {
        flush_span_work(cursor, &cursor->spans[i]);
        rrdeng_reader_close(cursor->spans[i].reader, NULL);
    }
    promql_physical_release(cursor->physical);
}

static void cursor_close(void *context __maybe_unused, void *handle,
                         const netdata_promql_accounting_context_t *account __maybe_unused) {
    PROMQL_CURSOR *cursor = handle;
    cursor_destroy(cursor);
    promql_free(cursor->spans);
    promql_free(cursor);
}

static netdata_promql_sample_t sample(time_t timestamp, uint64_t bits) {
    return (netdata_promql_sample_t){.time_ms = (int64_t)timestamp * 1000,
        .value = {.kind = NETDATA_PROMQL_VALUE_FLOAT, .payload.float_bits = bits}};
}

// A valued coarse boundary owns its complete interval. Missing or empty slots leave the fine input intact.
// A valued coarse boundary owns its complete interval. Missing or empty slots leave the fine input intact.
static bool counter_boundary_at(const PROMQL_CURSOR *cursor, const PROMQL_PROJECTION *projection,
                                uint32_t span, time_t *timestamp) {
    if(!span || span == projection->checked_boundary) return false;
    const RRDENG_READ_TIER_SPAN *old = &cursor->physical->spans[span - 1];
    if(!old->counter_boundary_s) return false;
    *timestamp = old->last + old->counter_boundary_s;
    return projection->next <= *timestamp;
}

static bool projection_reader(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection, uint32_t index,
                              time_t read_at, PROMQL_READ_FRAME *frame,
                              const RRDENG_READ_OPERATION *operation, netdata_promql_bytes_t *error) {
    if(projection->reader_span == index && projection->reader) return true;
    projection->reader_span = index;
    projection->reader = cursor->spans[index].reader;
    projection->page = (RRDENG_DEMAND_PAGE){0};
    projection->page_retained = false;
    if(projection->reader) return true;
    const RRDENG_READ_TIER_SPAN *span = &cursor->physical->spans[index];
    time_t first = span->first;
    RRDENG_READ_ERROR failure = {0};
    if(!rrdeng_reader_open(cursor->physical->metrics[span->tier], &cursor->physical->promises[span->tier],
                           first, span->last + span->counter_boundary_s, operation,
                           &cursor->spans[index].reader, &failure)) {
        reader_error(cursor, frame, failure, error);
        return false;
    }
    projection->reader = cursor->spans[index].reader;
    PROMQL_PROVIDER_CONTEXT *owner = cursor->physical->query->context;
    if(owner->selection_stats) promql_provider_count(owner, &owner->selection_stats->readers_opened, 1);
    return true;
}

static uint32_t point_interval(PROMQL_CURSOR *cursor, uint32_t span, uint32_t cadence) {
    if(span == UINT32_MAX || !cursor->physical->query->resolution.implicit_lookback_at) return 0;
    uint32_t tier = cursor->physical->spans[span].tier;
    return tier ? MIN(cadence, cursor->physical->promises[tier].selector_interval) : 0;
}

// Only positions at or after the permanent lower bound may stay retained.
static time_t projection_keep_from(const PROMQL_CURSOR *cursor) {
    return (time_t)MAX(INT64_C(1), promql_ceil_seconds(cursor->from_ms));
}

static bool projection_sample(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection,
                              const RRDENG_DEMAND_PAGE *page, uint32_t position,
                              const STORAGE_POINT *point, bool replay, PROMQL_READ_FRAME *frame,
                              const RRDENG_READ_OPERATION *operation, netdata_promql_bytes_t *error,
                              uint64_t *bits) {
    PROMQL_PHYSICAL *physical = cursor->physical;
    PROMQL_PROVIDER_CONTEXT *owner = physical->query->context;
    if(!page->data && isnan(point->sum)) {
        *bits = PROMQL_STALE_BITS;
        return true;
    }
    if(physical->incremental && !projection->projection_started) {
        bool native_counter = rrdeng_page_type_is_counter(pgd_type(page->data));
        physical->anchored = native_counter;
        physical->basis_selected = true;
        projection->counter = 0.0;
        if(native_counter) {
            RRDENG_READ_ERROR failure = {0};
            bool ok = replay ?
                rrdeng_reader_window_counter_before(projection->reader, position, &projection->counter, operation, &failure) :
                rrdeng_reader_counter_before(projection->reader, position, &projection->counter, operation, &failure);
            if(!ok) {
                reader_error(cursor, frame, failure, error);
                return false;
            }
            if(position) promql_provider_count(owner, &owner->storage_points[physical->spans[projection->reader_span].tier], 1);
        }
        projection->projection_started = true;
    }
    double value;
    if(physical->incremental) {
        bool native_counter = rrdeng_page_type_is_counter(pgd_type(page->data));
        bool positive = native_counter || owner->absolute;
        bool valid = native_counter ? storage_counter_fold(&projection->counter, point, positive) :
                                      storage_counter_fold_legacy(&projection->counter, point, positive);
        promql_provider_count(owner, &owner->reconstruction_points, 1);
        if(!valid) {
            reader_error(cursor, frame, (RRDENG_READ_ERROR){.code = RRDENG_READ_PAYLOAD, .slot = position}, error);
            return false;
        }
        value = projection->counter;
    }
    else value = point->count ? (double)point->sum / point->count : NAN;
    *bits = isnan(point->sum) ? PROMQL_STALE_BITS : netdata_promql_double_bits(value);
    return true;
}

static int64_t before_timestamp(int64_t value) {
    return value == INT64_MIN ? INT64_MIN : value - 1;
}

static netdata_promql_point_t point_result(time_t timestamp, uint64_t bits, uint32_t interval) {
    return (netdata_promql_point_t){
        .sample = sample(timestamp, bits),
        .rollup_interval_s = interval,
    };
}

// Shared forward/replay projection. A future timestamp is left unread in C's forward decoder state.
static uint32_t project_next(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection, int64_t until_ms,
                             bool replay, const netdata_promql_callback_control_t *control,
                             netdata_promql_point_t *out, netdata_promql_bytes_t *error) {
    if(cursor->error_status) return cursor->error_status;
    PROMQL_PHYSICAL *physical = cursor->physical;
    PROMQL_PROVIDER_CONTEXT *owner = physical->query->context;
    PROMQL_READ_FRAME frame;
    RRDENG_READ_OPERATION operation = promql_read_operation(&frame, control);
    while(!projection->ended) {
        if(replay && projection->next > promql_floor_seconds(until_ms))
            return NETDATA_PROMQL_END;
        if(replay) {
            uint32_t index = projection->reader_span == UINT32_MAX ? 0 : projection->reader_span;
            while(index < physical->span_count && physical->spans[index].last < projection->next) index++;
            if(index == physical->span_count) return NETDATA_PROMQL_END;
            RRDENG_READ_TIER_SPAN span = physical->spans[index];
            time_t read_at = MAX(projection->next, span.first);
            // A valued coarse boundary belongs to the previous span, exactly as the forward path reads it.
            time_t boundary_at = 0;
            if(index && index != projection->checked_boundary && physical->spans[index - 1].counter_boundary_s &&
               projection->next <= (boundary_at = physical->spans[index - 1].last + physical->spans[index - 1].counter_boundary_s) &&
               boundary_at <= projection->last && boundary_at <= promql_floor_seconds(until_ms)) {
                uint32_t boundary_span = index - 1;
                RRDENG_READ_TIER_SPAN coarse = physical->spans[boundary_span];
                if(!projection_reader(cursor, projection, boundary_span, boundary_at, &frame, &operation, error))
                    return cursor->error_status;
                RRDENG_DEMAND_PAGE boundary_page;
                RRDENG_READ_ERROR boundary_failure = {0};
                RRDENG_DEMAND_STATUS boundary_status;
                do {
                    boundary_status = rrdeng_reader_window_next(projection->reader, projection_keep_from(cursor),
                                                                &operation, &boundary_page, &boundary_failure);
                } while(boundary_status != RRDENG_DEMAND_ERROR && boundary_status != RRDENG_DEMAND_END &&
                        boundary_page.last < boundary_at);
                if(boundary_status == RRDENG_DEMAND_ERROR) return reader_error(cursor, &frame, boundary_failure, error);
                bool valued = boundary_status == RRDENG_DEMAND_READY;
                uint32_t boundary_position = boundary_page.first && boundary_at > boundary_page.first ?
                    (uint32_t)(((uint64_t)(boundary_at - boundary_page.first) + boundary_page.cadence - 1) / boundary_page.cadence) : 0;
                valued = valued && boundary_position < boundary_page.entries &&
                    boundary_page.cadence == physical->promises[coarse.tier].cadence &&
                    boundary_page.first + (time_t)boundary_position * boundary_page.cadence == boundary_at;
                if(valued) {
                    STORAGE_POINT boundary_point = STORAGE_POINT_UNSET;
                    if(!rrdeng_reader_point(projection->reader, boundary_position, &boundary_point, NULL, &boundary_failure))
                        return reader_error(cursor, &frame, boundary_failure, error);
                    uint64_t boundary_bits;
                    if(!projection_sample(cursor, projection, &boundary_page, boundary_position, &boundary_point, true,
                                          &frame, &operation, error, &boundary_bits))
                        return cursor->error_status;
                    projection->checked_boundary = index;
                    cursor_advance(projection, boundary_at, 1);
                    flush_span_work(cursor, &cursor->spans[boundary_span]);
                    // The boundary read replaced the forward page, so every replay window re-arms.
                    for(uint32_t i = 0; i < physical->span_count; i++) cursor->spans[i].replay_open = false;
                    *out = point_result(boundary_at, boundary_bits,
                                        point_interval(cursor, boundary_span, boundary_page.cadence));
                    return NETDATA_PROMQL_OK;
                }
                // An invalid coarse boundary never wins over the fine input at this position.
                projection->checked_boundary = index;
            }
            if(read_at > projection->last || read_at > promql_floor_seconds(until_ms)) return NETDATA_PROMQL_END;
            if(!projection_reader(cursor, projection, index, read_at, &frame, &operation, error))
                return cursor->error_status;
            PROMQL_SPAN_STATE *owner_span = &cursor->spans[index];
            RRDENG_READ_ERROR failure = {0};
            if(!owner_span->replay_open) {
                time_t last = MAX(read_at, promql_floor_seconds(projection->window_until_ms));
                if(!rrdeng_reader_window_begin(projection->reader, read_at, last, &operation, &failure))
                    return reader_error(cursor, &frame, failure, error);
                owner_span->replay_open = true;
            }
            else if(!rrdeng_reader_window_extend(projection->reader,
                                                 promql_floor_seconds(projection->window_until_ms), &failure))
                return reader_error(cursor, &frame, failure, error);
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            RRDENG_DEMAND_STATUS status = rrdeng_reader_window_read(projection->reader, &point, &operation, &failure);
            if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, &frame, failure, error);
            if(status == RRDENG_DEMAND_END) {
                // The active decoder reached its current window end. A later larger bound extends it.
                if(promql_floor_seconds(projection->window_until_ms) < span.last + span.counter_boundary_s)
                    return NETDATA_PROMQL_END;
                cursor_advance(projection, span.last, 1);
                continue;
            }
            flush_span_work(cursor, &cursor->spans[index]);
            uint32_t position = rrdeng_reader_window_position(projection->reader);
            PGD *data = rrdeng_reader_window_last_gap(projection->reader) ? NULL :
                rrdeng_reader_window_page(projection->reader);
            RRDENG_DEMAND_PAGE page = {.data = data, .cadence = point.end_time_s - point.start_time_s};
            uint64_t bits;
            if(!projection_sample(cursor, projection, &page, position, &point, true, &frame, &operation, error, &bits))
                return cursor->error_status;
            cursor_advance(projection, point.end_time_s, 1);
            if(point.end_time_s < projection->wanted) continue;
            *out = point_result(point.end_time_s, bits, point_interval(cursor, index, page.cadence));
            return NETDATA_PROMQL_OK;
        }

        uint32_t span_index = 0;
        while(span_index < physical->span_count && physical->spans[span_index].last < projection->next) span_index++;
        if(span_index == physical->span_count) break;
        time_t read_at = projection->next;
        bool boundary = counter_boundary_at(cursor, projection, span_index, &read_at);
        if(boundary) {
            projection->checked_boundary = span_index;
            span_index--;
        }
        RRDENG_READ_TIER_SPAN span = physical->spans[span_index];
        if(!boundary) {
            projection->next = MAX(projection->next, span.first);
            if(projection->next > projection->last) break;
            read_at = projection->next;
        }
        if(!projection_reader(cursor, projection, span_index, read_at, &frame, &operation, error))
            return cursor->error_status;
        RRDENG_DEMAND_PAGE previous = projection->page;
        RRDENG_DEMAND_PAGE page = projection->page;
        RRDENG_DEMAND_STATUS status = RRDENG_DEMAND_READY;
        RRDENG_READ_ERROR failure = {0};
        // A retained page that still covers the position is reused, so sequential points never restart its codec.
        if(!projection->page_retained || !page.data || read_at < page.first || read_at > page.last) {
            projection->page_retained = false;
            do {
                status = rrdeng_reader_window_next(projection->reader, projection_keep_from(cursor),
                                                   &operation, &page, &failure);
            } while(status != RRDENG_DEMAND_ERROR && status != RRDENG_DEMAND_END && page.last < read_at);
        }
        if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, &frame, failure, error);
        if(status == RRDENG_DEMAND_END) {
            projection->page_retained = false;
            // An invalid coarse boundary must not skip the fine input at this position.
            if(boundary) continue;
            cursor_advance(projection, span.last, 1);
            continue;
        }
        if(status == RRDENG_DEMAND_GAP) {
            projection->page_retained = false;
            if(boundary) continue;
            time_t duration = page.last - page.first + 1;
            if(page.cadence && duration >= (time_t)page.cadence) {
                time_t marker = MAX(page.first + duration % page.cadence, projection->wanted);
                if(marker <= MIN(MIN(page.last, span.last), projection->last)) {
                    if(marker > promql_floor_seconds(until_ms)) {
                        cursor->pending_marker = true;
                        cursor->pending_marker_ms = marker * 1000;
                        cursor->pending_marker_next = MIN(page.last, span.last);
                        cursor->pending_marker_interval = point_interval(cursor, span_index, page.cadence);
                        return NETDATA_PROMQL_BEFORE_NEXT;
                    }
                    cursor_advance(projection, MIN(page.last, span.last), 1);
                    *out = point_result(marker, PROMQL_STALE_BITS, point_interval(cursor, span_index, page.cadence));
                    return NETDATA_PROMQL_OK;
                }
            }
            cursor_advance(projection, MIN(page.last, span.last), 1);
            continue;
        }
        bool new_page = previous.data != page.data || previous.first != page.first;
        projection->page = page;
        projection->page_retained = true;
        if(new_page) promql_provider_count(owner, &owner->storage_pages[span.tier], 1);
        uint32_t position = read_at > page.first ?
            (uint32_t)(((uint64_t)(read_at - page.first) + page.cadence - 1) / page.cadence) : 0;
        STORAGE_POINT point = STORAGE_POINT_UNSET;
        if(boundary) {
            if(position >= page.entries || page.cadence != physical->promises[span.tier].cadence ||
               page.first + (time_t)position * page.cadence != read_at) continue;
            if(read_at > projection->last) {
                projection->ended = true;
                break;
            }
            span.last = read_at;
        }
        if(position >= page.entries) {
            cursor_advance(projection, MIN(page.last, span.last), 1);
            continue;
        }
        time_t timestamp = page.first + (time_t)position * page.cadence;
        if(timestamp > span.last || timestamp > projection->last || timestamp > promql_floor_seconds(until_ms))
            return NETDATA_PROMQL_BEFORE_NEXT;
        // The ABI checks cancellation on the row and on page load. Slot and promise validation still run here.
        if(!rrdeng_reader_point(projection->reader, position, &point, NULL, &failure))
            return reader_error(cursor, &frame, failure, error);
        promql_provider_count(owner, &owner->storage_points[span.tier], 1);
        uint64_t bits;
        if(!projection_sample(cursor, projection, &page, position, &point, false, &frame, &operation, error, &bits))
            return cursor->error_status;
        cursor_advance(projection, timestamp, 1);
        if(new_page) flush_span_work(cursor, &cursor->spans[span_index]);
        if(timestamp < projection->wanted) continue;
        *out = point_result(timestamp, bits, point_interval(cursor, span_index, page.cadence));
        return NETDATA_PROMQL_OK;
    }
    return NETDATA_PROMQL_END;
}

static uint32_t cursor_next(void *context __maybe_unused, void *handle, int64_t until_ms,
                            const netdata_promql_callback_control_t *control, netdata_promql_point_t *out,
                            netdata_promql_bytes_t *error) {
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    if(cursor->pending_marker) {
        if(cursor->pending_marker_ms > until_ms) {
            cursor->to_ms = until_ms;
            return NETDATA_PROMQL_BEFORE_NEXT;
        }
        cursor->pending_marker = false;
        cursor_advance(&cursor->forward, cursor->pending_marker_next, 1);
        *out = point_result((time_t)(cursor->pending_marker_ms / 1000), PROMQL_STALE_BITS,
                            cursor->pending_marker_interval);
        cursor->to_ms = cursor->pending_marker_ms;
        return NETDATA_PROMQL_OK;
    }
    uint32_t status = project_next(cursor, &cursor->forward, until_ms, false, control, out, error);
    if(status == NETDATA_PROMQL_OK) cursor->to_ms = out->sample.time_ms;
    else if(status == NETDATA_PROMQL_BEFORE_NEXT) cursor->to_ms = until_ms;
    else if(status == NETDATA_PROMQL_END) cursor->to_ms = cursor->bounds.end_ms;
    return status;
}

static void forget_reader(PROMQL_CURSOR *cursor, RRDENG_READER *reader) {
    PROMQL_PROJECTION *projections[] = {&cursor->forward, &cursor->from, &cursor->replay};
    for(size_t i = 0; i < sizeof(projections) / sizeof(projections[0]); i++) {
        if(projections[i]->reader == reader) {
            projections[i]->reader = NULL;
            projections[i]->reader_span = UINT32_MAX;
            projections[i]->page = (RRDENG_DEMAND_PAGE){0};
            projections[i]->page_retained = false;
        }
    }
}

static void start_replay(PROMQL_CURSOR *cursor, int64_t until_ms) {
    cursor->replay = cursor->from;
    cursor->replay.window_until_ms = until_ms;
    for(uint32_t i = 0; i < cursor->physical->span_count; i++)
        cursor->spans[i].replay_open = false;
}

// A visited gauge slot establishes the lower projection without reconstructing the discarded values.
static bool gauge_lower_after_point(const PROMQL_CURSOR *cursor, time_t first) {
    const PROMQL_PHYSICAL *physical = cursor->physical;
    const PROMQL_PROJECTION *forward = &cursor->forward;
    if(physical->incremental || physical->span_count != 1 || physical->spans[0].tier != 0 ||
       !forward->page_retained || !forward->page.data || !forward->page.cadence ||
       first <= physical->spans[0].first || first > physical->spans[0].last || first > forward->last)
        return false;
    time_t previous = first - 1;
    return previous < forward->next && previous >= forward->page.first && previous <= forward->page.last &&
        (previous - forward->page.first) % forward->page.cadence == 0;
}

static uint32_t cursor_release(void *context __maybe_unused, void *handle, int64_t from_ms,
                               const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    if(from_ms <= cursor->from_ms) return NETDATA_PROMQL_OK;
    PROMQL_PHYSICAL *physical = cursor->physical;
    PROMQL_READ_FRAME frame;
    RRDENG_READ_OPERATION operation = promql_read_operation(&frame, control);
    if(cursor->pending_marker && cursor->pending_marker_ms < from_ms) {
        // A stale marker below the new lower bound is discarded with its gap.
        cursor->pending_marker = false;
        cursor_advance(&cursor->forward, cursor->pending_marker_next, 1);
    }
    time_t first = promql_ceil_seconds(from_ms);
    if(from_ms > cursor->to_ms) {
        // Fold up to the first unread successor. The point at from stays in the forward decoder.
        while(!cursor->forward.ended) {
            netdata_promql_point_t point;
            uint32_t status = project_next(cursor, &cursor->forward, before_timestamp(from_ms), false,
                                           control, &point, error);
            if(status == NETDATA_PROMQL_OK) continue;
            if(status == NETDATA_PROMQL_BEFORE_NEXT || status == NETDATA_PROMQL_END) break;
            return status;
        }
        cursor->to_ms = before_timestamp(from_ms);
        cursor->from = cursor->forward;
    }
    else if(gauge_lower_after_point(cursor, first)) {
        cursor->from = cursor->forward;
        cursor->from.next = first;
        cursor->from.ended = false;
    }
    else {
        // Folding the discarded prefix starts a new replay from the saved lower anchor.
        start_replay(cursor, before_timestamp(from_ms));
        while(!cursor->replay.ended) {
            netdata_promql_point_t point;
            uint32_t status = project_next(cursor, &cursor->replay, before_timestamp(from_ms), true, control,
                                           &point, error);
            if(status == NETDATA_PROMQL_OK) continue;
            if(status == NETDATA_PROMQL_END || status == NETDATA_PROMQL_BEFORE_NEXT) break;
            return status;
        }
        cursor->from = cursor->replay;
    }
    for(uint32_t i = 0; i < physical->span_count; i++) {
        PROMQL_SPAN_STATE *span = &cursor->spans[i];
        if(!span->reader) continue;
        if(first > physical->spans[i].last + physical->spans[i].counter_boundary_s) {
            flush_span_work(cursor, span);
            RRDENG_READER *reader = span->reader;
            rrdeng_reader_close(reader, &operation);
            span->reader = NULL;
            span->replay_open = false;
            forget_reader(cursor, reader);
            continue;
        }
        RRDENG_READ_ERROR failure = {0};
        if(!rrdeng_reader_window_release(span->reader, first, &operation, &failure))
            return reader_error(cursor, &frame, failure, error);
        // Prefix folding preserves the forward decoder and any page that still covers its successor.
        cursor->from.page_retained = false;
        cursor->replay.page_retained = false;
        flush_span_work(cursor, span);
    }
    cursor->from_ms = from_ms;
    cursor->replay_active = false;
    return NETDATA_PROMQL_OK;
}

static uint32_t cursor_window(void *context __maybe_unused, void *handle, int64_t first_ms,
                              const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    if(first_ms < cursor->from_ms || first_ms > MAX(cursor->from_ms, cursor->to_ms))
        return promql_provider_error(cursor->physical->query->context, "window outside retained input", error);
    start_replay(cursor, before_timestamp(first_ms));
    cursor->replay_active = true;
    if(first_ms > cursor->to_ms) {
        // The new lower anchor is still unread after a release past to.
        cursor->replay.ended = true;
        return NETDATA_PROMQL_OK;
    }
    time_t first = promql_ceil_seconds(first_ms);
    cursor->replay.wanted = first;
    while(!cursor->replay.ended) {
        netdata_promql_point_t point;
        uint32_t status = project_next(cursor, &cursor->replay, cursor->replay.window_until_ms, true, control, &point, error);
        if(status == NETDATA_PROMQL_OK) continue;
        if(status == NETDATA_PROMQL_END || status == NETDATA_PROMQL_BEFORE_NEXT) break;
        return status;
    }
    if(!cursor->physical->incremental) cursor->replay.next = MAX(cursor->replay.next, first);
    cursor->replay.window_until_ms = cursor->to_ms;
    return NETDATA_PROMQL_OK;
}

static uint32_t cursor_window_next(void *context __maybe_unused, void *handle, int64_t until_ms,
                                   const netdata_promql_callback_control_t *control,
                                   netdata_promql_point_t *out, netdata_promql_bytes_t *error) {
    PROMQL_CURSOR *cursor = handle;
    if(!cursor->replay_active)
        return promql_provider_error(cursor->physical->query->context, "window replay was not started", error);
    cursor->replay.window_until_ms = MIN(until_ms, cursor->to_ms);
    uint32_t status = project_next(cursor, &cursor->replay, cursor->replay.window_until_ms, true, control, out, error);
    return status == NETDATA_PROMQL_BEFORE_NEXT ? NETDATA_PROMQL_END : status;
}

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
        .cursor_next = cursor_next, .cursor_release = cursor_release,
        .cursor_window = cursor_window, .cursor_window_next = cursor_window_next,
        .query_tier_plan = set_tier_plan, .series_selector_span = selector_span,
        .temporary_create = temporary_create, .temporary_read = temporary_read, .temporary_write = temporary_write,
        .temporary_resources = resources, .temporary_close = temporary_close,
    };
}
