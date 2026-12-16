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

#define FROM_FORWARD (UINT16_MAX - 1)
_Static_assert(RRDENG_READ_MAX_SPANS < FROM_FORWARD, "leave room for the shared and unopened positions");

typedef struct {
    uint16_t reader_span, checked_boundary;
    bool projection_started, ended;
    time_t next;
    double counter;
} PROMQL_POSITION;

typedef struct {
    PROMQL_POSITION pos;
    RRDENG_READER *reader;
    time_t wanted;
} PROMQL_PROJECTION;

typedef struct {
    RRDENG_READER *reader;
    RRDENG_READER_WORK flushed;
    bool replay_open;
} PROMQL_SPAN_STATE;

enum {
    PAGE_GAUGE,
    PAGE_GAUGE_PACKED,
    PAGE_COUNTER_NATIVE,
    PAGE_COUNTER_LEGACY,
    PAGE_COUNTER_LEGACY_ABSOLUTE,
};

typedef struct promql_cursor {
    PROMQL_PHYSICAL *physical;
    struct promql_cursor *prev, *next;
    netdata_promql_bounds_t bounds;
    RRDENG_DEMAND_PAGE forward_page;
    PROMQL_PROJECTION forward, replay;
    PROMQL_POSITION from;
    int64_t from_ms, to_ms, pending_marker_ms;
    time_t last, pending_marker_next;
    bool replay_active, pending_marker, forward_page_retained;
    uint8_t page_kind;
    uint32_t error_status;
    uint32_t page_limit, page_accounted;
#ifdef NETDATA_PROMQL_QUALIFICATION
    uint64_t traced_positions;
    int64_t traced_first, traced_last;
    bool repeated_position;
#endif
    PROMQL_SPAN_STATE spans[];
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

static NEVER_INLINE_COLD uint32_t reader_error_control(PROMQL_CURSOR *cursor,
                            const netdata_promql_callback_control_t *control, RRDENG_READ_ERROR failure,
                            netdata_promql_bytes_t *error) {
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    return reader_error(cursor, &frame, failure, error);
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
                          int64_t implicit_first_ms __maybe_unused) {
    PROMQL_PROVIDER_QUERY *query = handle;
    query->resolution = (RRDENG_READ_RESOLUTION){
        .max_cadence = (uint32_t)MIN(ceiling_ms / 1000, (int64_t)UINT32_MAX),
        .last_evaluation = (time_t)MAX(INT64_C(0), MIN(promql_floor_seconds(last_ms), (int64_t)nd_time_t_max())),
        .fine_tail = !counter && !average,
    };
    query->resolution_counter = counter;
    query->resolution_average = average;
}

static void query_close(void *context __maybe_unused, void *handle,
                         const netdata_promql_accounting_context_t *account __maybe_unused) {
    PROMQL_PROVIDER_QUERY *query = handle;
    internal_fatal(query->used || query->hosts, "PromQL query closed before its provider descendants");
    promql_free(query->physical);
    promql_checkpoint_backing_close(&query->checkpoints);
    promql_free(query);
}

// All native buffers and wrappers already carry allocation handles.
extern netdata_promql_resources_t netdata_promql_accounted_resources(void *, void *,
                                                                    const netdata_promql_accounting_context_t *);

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
    projection->pos.reader_span = UINT16_MAX;
    projection->pos.next = MIN(physical->query->first, physical->span_count ? physical->spans[0].first : 0);
    projection->wanted = MAX(promql_ceil_seconds(cursor->bounds.start_ms), INT64_C(1));
    if(!physical->incremental) projection->pos.next = MAX(projection->pos.next, projection->wanted);
    projection->pos.ended = physical->query->empty || projection->wanted > cursor->last;
}

static void cursor_advance(const PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection, time_t timestamp, uint32_t increment) {
    if(nd_time_t_add_compare(timestamp, increment, cursor->last) > 0) {
        projection->pos.next = cursor->last;
        projection->pos.ended = true;
    }
    else projection->pos.next = nd_time_t_add_saturating(timestamp, increment);
}

static uint32_t cursor_open(void *context, void *handle, netdata_promql_bounds_t bounds,
                            const netdata_promql_callback_control_t *control, netdata_promql_cursor_open_t *out,
                            netdata_promql_bytes_t *error) {
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    if(!promql_read_poll(&frame)) return frame.interrupted;
    const PROMQL_SERIES *series = handle;
    PROMQL_PHYSICAL *physical = series->physical;
    PROMQL_PROVIDER_CONTEXT *owner = context;
    size_t spans = physical->span_count;
    if(spans > (SIZE_MAX - sizeof(PROMQL_CURSOR)) / sizeof(PROMQL_SPAN_STATE))
        return promql_provider_error(owner, "cannot account cursor spans", error);
    PROMQL_CURSOR *cursor = promql_malloc(frame.account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD,
                                          sizeof(*cursor) + spans * sizeof(*cursor->spans));
    if(!cursor) return promql_provider_error(owner, "cannot account point cursor", error);
    cursor->physical = physical;
    cursor->bounds = bounds;
    cursor->last = (time_t)MAX(INT64_C(0), MIN(promql_floor_seconds(bounds.end_ms), (int64_t)physical->query->last));
    cursor->from_ms = bounds.start_ms;
    cursor->to_ms = bounds.start_ms;
    projection_initialize(cursor, &cursor->forward);
    cursor->from = cursor->forward.pos;
    cursor->replay = cursor->forward;
    physical->references++;
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(physical->query->cursors, cursor, prev, next);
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
    if(!span->reader || !cursor->physical->query->context->selection_stats) return;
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

static void count_page_points(PROMQL_CURSOR *cursor, uint32_t count) {
    PROMQL_PROVIDER_CONTEXT *owner = cursor->physical->query->context;
    promql_provider_count(owner, &owner->storage_points[cursor->physical->spans[0].tier], count);
    if(cursor->physical->incremental)
        promql_provider_count(owner, &owner->reconstruction_points, count);
}

// The projection advances by one second, even between widely spaced samples.
static inline uint64_t page_position(const RRDENG_DEMAND_PAGE *page, time_t next) {
    uint64_t distance = (uint64_t)(next - page->first);
    if(likely(page->cadence == 1)) return distance;
    return (distance + page->cadence - 1) / page->cadence;
}

static void flush_page_points(PROMQL_CURSOR *cursor) {
    if(!cursor->page_limit) return;
    const PROMQL_PROJECTION *forward = &cursor->forward;
    // At the final slot, next stays at the last timestamp and ended supplies the advance.
    uint32_t position = (uint32_t)page_position(&cursor->forward_page, forward->pos.next) + forward->pos.ended;
    uint32_t count = position - cursor->page_accounted;
    if(count) {
        count_page_points(cursor, count);
        cursor->page_accounted = position;
    }
}

static void cursor_destroy(PROMQL_CURSOR *cursor) {
    DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(cursor->physical->query->cursors, cursor, prev, next);
    flush_page_points(cursor);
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
    promql_free(cursor);
}

// A valued coarse boundary owns its complete interval. Missing or empty slots leave the fine input intact.
static bool counter_boundary_at(const PROMQL_CURSOR *cursor, const PROMQL_PROJECTION *projection,
                                uint32_t span, time_t *timestamp) {
    if(!span || span == projection->pos.checked_boundary) return false;
    const RRDENG_READ_TIER_SPAN *old = &cursor->physical->spans[span - 1];
    if(!old->counter_boundary_s) return false;
    *timestamp = old->last + old->counter_boundary_s;
    return projection->pos.next <= *timestamp;
}

static time_t projection_keep_from(const PROMQL_CURSOR *cursor);

static bool cursor_anchor_pins(const PROMQL_CURSOR *cursor) {
    return cursor->physical->query->context->anchor_pins;
}

static uint32_t lower_anchor_span(const PROMQL_CURSOR *cursor, time_t first) {
    uint32_t index = 0;
    while(index < cursor->physical->span_count &&
          first > cursor->physical->spans[index].last + cursor->physical->spans[index].counter_boundary_s)
        index++;
    return index;
}

static void cursor_anchor_roles(PROMQL_CURSOR *cursor, time_t first) {
    if(!cursor_anchor_pins(cursor)) return;
    uint32_t lower = lower_anchor_span(cursor, first);
    for(uint32_t i = 0; i < cursor->physical->span_count; i++)
        if(cursor->spans[i].reader)
            rrdeng_reader_window_roles(cursor->spans[i].reader, i == lower, i == cursor->forward.pos.reader_span);
}

static bool projection_reader(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection, uint32_t index,
                              time_t read_at, PROMQL_READ_FRAME *frame,
                              const RRDENG_READ_OPERATION *operation, netdata_promql_bytes_t *error) {
    if(projection->pos.reader_span == index && projection->reader) return true;
    projection->pos.reader_span = index;
    projection->reader = cursor->spans[index].reader;
    if(projection == &cursor->forward) {
        cursor->forward_page = (RRDENG_DEMAND_PAGE){0};
        cursor->forward_page_retained = false;
    }
    if(projection->reader) {
        if(projection == &cursor->forward) cursor_anchor_roles(cursor, projection_keep_from(cursor));
        return true;
    }
    const RRDENG_READ_TIER_SPAN *span = &cursor->physical->spans[index];
    time_t first = span->first;
    RRDENG_READ_ERROR failure = {0};
    if(!rrdeng_reader_open(cursor->physical->metrics[span->tier], &cursor->physical->promises[span->tier],
                           first, span->last + span->counter_boundary_s, operation,
                           &cursor->spans[index].reader, &failure)) {
        reader_error(cursor, frame, failure, error);
        return false;
    }
    if(cursor_anchor_pins(cursor)) {
        rrdeng_reader_window_anchor_pins(cursor->spans[index].reader);
        cursor_anchor_roles(cursor, projection_keep_from(cursor));
    }
    projection->reader = cursor->spans[index].reader;
    PROMQL_PROVIDER_CONTEXT *owner = cursor->physical->query->context;
    if(owner->selection_stats) promql_provider_count(owner, &owner->selection_stats->readers_opened, 1);
    return true;
}

// Only positions at or after the permanent lower bound may stay retained.
static time_t projection_keep_from(const PROMQL_CURSOR *cursor) {
    return (time_t)MAX(INT64_C(1), promql_ceil_seconds(cursor->from_ms));
}

static uint64_t gauge_bits(NETDATA_DOUBLE sum, uint32_t count) {
    if(isnan(sum)) return PROMQL_STALE_BITS;
    if(count == 1) return netdata_promql_double_bits(sum);
    return netdata_promql_double_bits(count ? (double)sum / count : NAN);
}

static inline uint8_t counter_page_kind(const RRDENG_DEMAND_PAGE *page, const PROMQL_PROVIDER_CONTEXT *owner) {
    if(rrdeng_page_type_is_counter(pgd_type(page->data))) return PAGE_COUNTER_NATIVE;
    return owner->absolute ? PAGE_COUNTER_LEGACY_ABSOLUTE : PAGE_COUNTER_LEGACY;
}

static inline bool counter_bits(PROMQL_PROJECTION *projection, const STORAGE_POINT *point,
                                uint8_t kind, uint64_t *bits) {
    bool valid = kind == PAGE_COUNTER_NATIVE ? storage_counter_fold(&projection->pos.counter, point, true) :
                 storage_counter_fold_legacy(&projection->pos.counter, point, kind == PAGE_COUNTER_LEGACY_ABSOLUTE);
    if(!valid) return false;
    *bits = isnan(point->sum) ? PROMQL_STALE_BITS : netdata_promql_double_bits(projection->pos.counter);
    return true;
}

static bool projection_sample(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection,
                              const RRDENG_DEMAND_PAGE *page, uint32_t position,
                              const STORAGE_POINT *point, double origin, bool replay, PROMQL_READ_FRAME *frame,
                              const RRDENG_READ_OPERATION *operation, netdata_promql_bytes_t *error,
                              uint64_t *bits) {
    PROMQL_PHYSICAL *physical = cursor->physical;
    if(!physical->incremental) {
        *bits = gauge_bits(point->sum, point->count);
        return true;
    }
    PROMQL_PROVIDER_CONTEXT *owner = physical->query->context;
    if(!page->data && isnan(point->sum)) {
        *bits = PROMQL_STALE_BITS;
        return true;
    }
    uint8_t kind = counter_page_kind(page, owner);
    if(!projection->pos.projection_started) {
        physical->anchored = kind == PAGE_COUNTER_NATIVE;
        physical->basis_selected = true;
        projection->pos.counter = 0.0;
        if(physical->anchored) {
            RRDENG_READ_ERROR failure = {0};
            if(!rrdeng_reader_check_origin(projection->reader, position, origin, replay, operation, &failure)) {
                reader_error(cursor, frame, failure, error);
                return false;
            }
            projection->pos.counter = origin;
        }
        projection->pos.projection_started = true;
    }
    bool valid = counter_bits(projection, point, kind, bits);
    promql_provider_count(owner, &owner->reconstruction_points, 1);
    if(!valid) {
        reader_error(cursor, frame, (RRDENG_READ_ERROR){.code = RRDENG_READ_PAYLOAD, .slot = position}, error);
        return false;
    }
    return true;
}

static int64_t before_timestamp(int64_t value) {
    return value == INT64_MIN ? INT64_MIN : value - 1;
}

static void write_point(PROMQL_SCALAR *out, int64_t time_ms, uint64_t bits) {
    *out = (PROMQL_SCALAR){.time_ms = time_ms, .bits = bits};
}

static void public_point(netdata_promql_point_t *out, const PROMQL_SCALAR *scalar) {
    out->sample.time_ms = scalar->time_ms;
    out->sample.start_time_ms = 0;
    out->sample.value.kind = NETDATA_PROMQL_VALUE_FLOAT;
    out->sample.value.reserved = 0;
    out->sample.value.payload.float_bits = scalar->bits;
    out->rollup_interval_s = 0;
    out->reserved = 0;
}

// Shared forward/replay projection. A future timestamp is left unread in C's forward decoder state.
static inline uint32_t projection_span(const PROMQL_PHYSICAL *p, const PROMQL_PROJECTION *projection) {
    uint32_t i = projection->pos.reader_span == UINT16_MAX ? 0 : projection->pos.reader_span;
    while(i < p->span_count && p->spans[i].last < projection->pos.next) i++;
    return i;
}

// Bound metadata probes even if none of the open neighbours share this extent.
// Only the next forward span is speculative. Replay demands still use their exact recorded locations.
static void cursor_read_ahead(void *context, struct rrdeng_read_ahead *ahead) {
    const PROMQL_READ_FRAME *frame = context;
    const PROMQL_CURSOR *peer = frame->cursor;
    for(size_t n = 0; n < MAX_PAGES_PER_EXTENT; n++) {
        const PROMQL_PHYSICAL *p = peer->physical;
        if(!peer->error_status && !peer->forward.pos.ended) {
            uint32_t i = projection_span(p, &peer->forward);
            if(i < p->span_count) {
                const RRDENG_READ_TIER_SPAN *span = &p->spans[i];
                RRDENG_GROUP_RANGE range = {
                    .metric = p->metrics[span->tier], .promise = &p->promises[span->tier],
                    .first = span->first, .last = span->last + span->counter_boundary_s,
                };
                if(!rrdeng_read_ahead_offer(ahead, range, peer->spans[i].reader, peer->last)) break;
            }
        }
        peer = peer->next ? peer->next : p->query->cursors;
        if(peer == frame->cursor) break;
    }
}

static RRDENG_READ_OPERATION cursor_operation(PROMQL_CURSOR *cursor, PROMQL_READ_FRAME *frame,
                                              const netdata_promql_callback_control_t *control) {
    RRDENG_READ_OPERATION operation = promql_read_operation(frame, control);
    frame->cursor = cursor;
    operation.read_ahead = cursor_read_ahead;
    return operation;
}

static uint32_t project_next(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection, int64_t until_ms,
                             bool replay, const netdata_promql_callback_control_t *control,
                             PROMQL_SCALAR *out, netdata_promql_bytes_t *error) {
    if(cursor->error_status) return cursor->error_status;
    if(!replay) {
        flush_page_points(cursor);
        cursor->page_limit = 0;
    }
    PROMQL_PHYSICAL *physical = cursor->physical;
    PROMQL_PROVIDER_CONTEXT *owner = physical->query->context;
    PROMQL_READ_FRAME frame;
    RRDENG_READ_OPERATION operation = cursor_operation(cursor, &frame, control);
    while(!projection->pos.ended) {
        if(replay && projection->pos.next > promql_floor_seconds(until_ms))
            return NETDATA_PROMQL_END;
        uint32_t span_index = projection_span(physical, projection);
        if(span_index == physical->span_count) return NETDATA_PROMQL_END;
        time_t read_at = projection->pos.next;
        bool boundary = counter_boundary_at(cursor, projection, span_index, &read_at);
        if(boundary) span_index--;
        RRDENG_READ_TIER_SPAN span = physical->spans[span_index];
        if(!boundary) read_at = MAX(projection->pos.next, span.first);
        // A rejected seam candidate must leave the projection untouched.
        double origin = NAN;
        double *capture = physical->incremental && !projection->pos.projection_started ? &origin : NULL;
        if(replay && boundary && cursor_anchor_pins(cursor)) {
            PROMQL_SPAN_STATE *retained = &cursor->spans[span_index];
            if(!retained->reader || !rrdeng_reader_window_reached(retained->reader, read_at)) {
                projection->pos.checked_boundary = span_index + 1;
                continue;
            }
            if(!projection_reader(cursor, projection, span_index, read_at, &frame, &operation, error))
                return cursor->error_status;
            RRDENG_READ_ERROR failure = {0};
            rrdeng_reader_window_reset(retained->reader);
            retained->replay_open = false;
            if(!rrdeng_reader_window_begin(retained->reader, read_at, read_at, &operation, &failure))
                return reader_error(cursor, &frame, failure, error);
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            RRDENG_DEMAND_STATUS status = rrdeng_reader_window_read_with_origin(retained->reader, &point, capture, &operation, &failure);
            if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, &frame, failure, error);
            PGD *data = status == RRDENG_DEMAND_READY && !rrdeng_reader_window_last_gap(retained->reader) ?
                rrdeng_reader_window_page(retained->reader) : NULL;
            if(!data || point.end_time_s != read_at || isnan(point.sum) ||
               point.end_time_s - point.start_time_s != physical->promises[span.tier].cadence) {
                projection->pos.checked_boundary = span_index + 1;
                rrdeng_reader_window_reset(retained->reader);
                continue;
            }
            if(read_at > promql_floor_seconds(until_ms)) {
                rrdeng_reader_window_reset(retained->reader);
                return NETDATA_PROMQL_END;
            }
            projection->pos.checked_boundary = span_index + 1;
            if(read_at > cursor->last) {
                rrdeng_reader_window_reset(retained->reader);
                projection->pos.ended = true;
                break;
            }
            RRDENG_DEMAND_PAGE page = {.data = data, .cadence = point.end_time_s - point.start_time_s};
            uint64_t bits;
            uint32_t position = rrdeng_reader_window_position(retained->reader);
            if(!projection_sample(cursor, projection, &page, position, &point, origin, true, &frame, &operation, error, &bits))
                return cursor->error_status;
            rrdeng_reader_window_reset(retained->reader);
            flush_span_work(cursor, retained);
            cursor_advance(cursor, projection, read_at, 1);
            if(read_at < projection->wanted) continue;
            write_point(out, (int64_t)read_at * 1000, bits);
            return NETDATA_PROMQL_OK;
        }
        if(replay && !boundary) {
            if(read_at > cursor->last || read_at > promql_floor_seconds(until_ms)) return NETDATA_PROMQL_END;
            if(!projection_reader(cursor, projection, span_index, read_at, &frame, &operation, error))
                return cursor->error_status;
            PROMQL_SPAN_STATE *owner_span = &cursor->spans[span_index];
            RRDENG_READ_ERROR failure = {0};
            time_t last = MIN(span.last, MIN(cursor->last, promql_floor_seconds(until_ms)));
            if(!owner_span->replay_open) {
                if(!rrdeng_reader_window_begin(projection->reader, read_at, last, &operation, &failure))
                    return reader_error(cursor, &frame, failure, error);
                owner_span->replay_open = true;
            }
            else if(!rrdeng_reader_window_extend(projection->reader, last, &failure))
                return reader_error(cursor, &frame, failure, error);
            STORAGE_POINT point;
            RRDENG_DEMAND_STATUS status = rrdeng_reader_window_read_with_origin(projection->reader, &point, capture, &operation, &failure);
            if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, &frame, failure, error);
            if(status == RRDENG_DEMAND_END) {
                // The active decoder reached its current window end. A later larger bound extends it.
                if(last < span.last)
                    return NETDATA_PROMQL_END;
                if(cursor_anchor_pins(cursor)) {
                    rrdeng_reader_window_reset(owner_span->reader);
                    owner_span->replay_open = false;
                }
                cursor_advance(cursor, projection, span.last, 1);
                continue;
            }
            flush_span_work(cursor, &cursor->spans[span_index]);
            uint32_t position = rrdeng_reader_window_position(projection->reader);
            PGD *data = rrdeng_reader_window_last_gap(projection->reader) ? NULL :
                rrdeng_reader_window_page(projection->reader);
            RRDENG_DEMAND_PAGE page = {.data = data, .cadence = point.end_time_s - point.start_time_s};
            uint64_t bits;
            if(!projection_sample(cursor, projection, &page, position, &point, origin, true, &frame, &operation, error, &bits))
                return cursor->error_status;
            cursor_advance(cursor, projection, point.end_time_s, 1);
            if(point.end_time_s < projection->wanted) continue;
            write_point(out, (int64_t)point.end_time_s * 1000, bits);
            return NETDATA_PROMQL_OK;
        }

        if(!boundary) {
            projection->pos.next = read_at;
            if(read_at > cursor->last) break;
        }
        if(!projection_reader(cursor, projection, span_index, read_at, &frame, &operation, error))
            return cursor->error_status;
        const RRDENG_DEMAND_PAGE *retained = boundary ? rrdeng_reader_front_page(projection->reader) :
            (cursor->forward_page_retained ? &cursor->forward_page : NULL);
        RRDENG_DEMAND_PAGE previous = retained ? *retained : (RRDENG_DEMAND_PAGE){0};
        RRDENG_DEMAND_PAGE page = previous;
        RRDENG_DEMAND_STATUS status = RRDENG_DEMAND_READY;
        RRDENG_READ_ERROR failure = {0};
        // A retained page that still covers the position is reused, so sequential points never restart its codec.
        if(!page.data || read_at < page.first || read_at > page.last) {
            if(!replay) cursor->forward_page_retained = false;
            do {
                status = rrdeng_reader_window_next(projection->reader, projection_keep_from(cursor),
                                                   &operation, &page, &failure);
            } while(status != RRDENG_DEMAND_ERROR && status != RRDENG_DEMAND_END && page.last < read_at);
        }
        if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, &frame, failure, error);
        if(status == RRDENG_DEMAND_END) {
            if(!replay) cursor->forward_page_retained = false;
            // An invalid coarse boundary must not skip the fine input at this position.
            if(boundary) { projection->pos.checked_boundary = span_index + 1; continue; }
            cursor_advance(cursor, projection, span.last, 1);
            continue;
        }
        if(status == RRDENG_DEMAND_GAP) {
            if(!replay) cursor->forward_page_retained = false;
            if(boundary) { projection->pos.checked_boundary = span_index + 1; continue; }
            time_t duration = page.last - page.first + 1;
            if(page.cadence && duration >= (time_t)page.cadence) {
                time_t marker = MAX(page.first + duration % page.cadence, projection->wanted);
                if(marker <= MIN(MIN(page.last, span.last), cursor->last)) {
                    if(marker > promql_floor_seconds(until_ms)) {
                        cursor->pending_marker = true;
                        cursor->pending_marker_ms = marker * 1000;
                        cursor->pending_marker_next = MIN(page.last, span.last);
                        return NETDATA_PROMQL_BEFORE_NEXT;
                    }
                    cursor_advance(cursor, projection, MIN(page.last, span.last), 1);
                    write_point(out, (int64_t)marker * 1000, PROMQL_STALE_BITS);
                    return NETDATA_PROMQL_OK;
                }
            }
            cursor_advance(cursor, projection, MIN(page.last, span.last), 1);
            continue;
        }
        bool new_page = previous.data != page.data || previous.first != page.first;
        if(!replay) {
            cursor->forward_page = page;
            cursor->forward_page_retained = true;
        }
        if(new_page) promql_provider_count(owner, &owner->storage_pages[span.tier], 1);
        uint32_t position = read_at > page.first ? (uint32_t)page_position(&page, read_at) : 0;
        STORAGE_POINT point;
        if(boundary) {
            bool exact = position < page.entries && page.cadence == physical->promises[span.tier].cadence &&
                         page.first + (time_t)position * page.cadence == read_at;
            if(exact) {
                if(!rrdeng_reader_point_with_origin(projection->reader, position, &point, capture, &failure))
                    return reader_error(cursor, &frame, failure, error);
                promql_provider_count(owner, &owner->storage_points[span.tier], 1);
            }
            if(!exact || isnan(point.sum)) {
                projection->pos.checked_boundary = span_index + 1;
                continue;
            }
            if(read_at > cursor->last) {
                projection->pos.ended = true;
                break;
            }
            span.last = read_at;
        }
        if(position >= page.entries) {
            cursor_advance(cursor, projection, MIN(page.last, span.last), 1);
            continue;
        }
        time_t timestamp = page.first + (time_t)position * page.cadence;
        if(timestamp > span.last || timestamp > cursor->last) {
            cursor_advance(cursor, projection, MIN(span.last, cursor->last), 1);
            continue;
        }
        if(timestamp > promql_floor_seconds(until_ms))
            return NETDATA_PROMQL_BEFORE_NEXT;
        if(boundary)
            projection->pos.checked_boundary = span_index + 1;
        else {
            // Cancellation is checked per row and page. Validate the payload at each slot.
            if(!rrdeng_reader_point_with_origin(projection->reader, position, &point, capture, &failure))
                return reader_error(cursor, &frame, failure, error);
            promql_provider_count(owner, &owner->storage_points[span.tier], 1);
        }
        uint64_t bits;
        if(!projection_sample(cursor, projection, &page, position, &point, origin, false, &frame, &operation, error, &bits))
            return cursor->error_status;
        cursor_advance(cursor, projection, timestamp, 1);
        if(new_page) flush_span_work(cursor, &cursor->spans[span_index]);
        if(timestamp < projection->wanted) continue;
        write_point(out, (int64_t)timestamp * 1000, bits);
        return NETDATA_PROMQL_OK;
    }
    return NETDATA_PROMQL_END;
}

static void bind_forward_page(PROMQL_CURSOR *cursor) {
    const PROMQL_PHYSICAL *physical = cursor->physical;
    const PROMQL_PROJECTION *forward = &cursor->forward;
    const RRDENG_DEMAND_PAGE *page = &cursor->forward_page;
    if(cursor->pending_marker || !cursor->forward_page_retained || forward->pos.ended || !forward->reader ||
       forward->pos.reader_span || physical->span_count != 1 || !page->cadence || !page->data ||
       (physical->incremental && (physical->spans[0].tier || page->cadence != 1 || !forward->pos.projection_started)))
        return;
    time_t last = MIN(MIN(page->last, physical->spans[0].last), cursor->last);
    if(forward->pos.next < MAX(page->first, forward->wanted) || forward->pos.next > last)
        return;
    uint64_t position = page_position(page, forward->pos.next);
    uint32_t limit = MIN((uint64_t)(last - page->first) / page->cadence + 1, page->entries);
    if(position >= limit) return;
    // The initial counter basis belongs to project_next. Only the format and
    // sign policy are page-local, the running projection crosses page changes.
    if(physical->incremental)
        cursor->page_kind = counter_page_kind(page, physical->query->context);
    else {
        uint32_t type = pgd_type(page->data);
        cursor->page_kind = type == RRDENG_PAGE_TYPE_ARRAY_32BIT || type == RRDENG_PAGE_TYPE_GORILLA_32BIT
                                ? PAGE_GAUGE_PACKED : PAGE_GAUGE;
    }
    cursor->page_accounted = position;
    cursor->page_limit = limit;
}

// The acknowledgement slot belongs to this synchronous callback only.
extern uint32_t netdata_promql_point_release(const netdata_promql_callback_control_t *control, int64_t **through);

// Save the lower projection, including the counter basis, before the first retained successor.
static inline void split_lower(PROMQL_CURSOR *cursor) {
    if(cursor->from.reader_span == FROM_FORWARD)
        cursor->from = cursor->forward.pos;
}

static uint32_t cursor_next_point(PROMQL_CURSOR *cursor, int64_t until_ms,
                                  const netdata_promql_callback_control_t *control, PROMQL_SCALAR *out,
                                  netdata_promql_bytes_t *error, int64_t *released) {
    if(cursor->error_status) return cursor->error_status;
    PROMQL_PROJECTION *forward = &cursor->forward;
    if(cursor->page_limit && !forward->pos.ended) {
        const RRDENG_DEMAND_PAGE *page = &cursor->forward_page;
        for(uint64_t position = page_position(page, forward->pos.next); position < cursor->page_limit; position++) {
            // Page binding proved the cursor and span bounds, which also bound this conversion.
            time_t timestamp = likely(page->cadence == 1) ? forward->pos.next :
                page->first + (time_t)position * page->cadence;
            int64_t time_ms = (int64_t)timestamp * 1000;
            if(time_ms > until_ms) {
                flush_page_points(cursor);
                cursor->to_ms = until_ms;
                return NETDATA_PROMQL_BEFORE_NEXT;
            }
            // A packed gauge has one value and its timestamp is already known.
            STORAGE_POINT point;
            RRDENG_READ_ERROR failure;
            bool packed = cursor->page_kind == PAGE_GAUGE_PACKED;
            bool valid = packed ? rrdeng_reader_gauge(forward->reader, (uint32_t)position, &point.sum, &failure)
                                : rrdeng_reader_point(forward->reader, (uint32_t)position, &point, NULL, &failure);
            if(!valid) {
                flush_page_points(cursor);
                return reader_error_control(cursor, control, failure, error);
            }
            // Both anchors stay on this bound page. An exact stale endpoint must reach the caller.
            bool consume = released && position + 1 < cursor->page_limit && page->cadence == 1 && position &&
                           !cursor->replay_active && !cursor->spans[0].replay_open &&
                           cursor->from_ms == (time_ms - 1000) + 1 &&
                           (time_ms < until_ms || !isnan(point.sum));
            if(!consume) split_lower(cursor);
            uint64_t bits;
            if(packed || cursor->page_kind == PAGE_GAUGE)
                bits = gauge_bits(point.sum, packed ? 1 : point.count);
            else if(!counter_bits(forward, &point, cursor->page_kind, &bits)) {
                // The slot was read and reconstruction attempted, but next has not advanced.
                flush_page_points(cursor);
                count_page_points(cursor, 1);
                failure = (RRDENG_READ_ERROR){.code = RRDENG_READ_PAYLOAD, .slot = (uint32_t)position};
                return reader_error_control(cursor, control, failure, error);
            }
            if(timestamp == cursor->last) {
                forward->pos.next = timestamp;
                forward->pos.ended = true;
            }
            else forward->pos.next = timestamp + 1;
            cursor->to_ms = time_ms;
            // A peer may inspect the counters before this reader asks for another page.
            if(position + 1 == cursor->page_limit)
                flush_page_points(cursor);
            else if(consume) {
                cursor->from.reader_span = FROM_FORWARD;
                cursor->from_ms = time_ms + 1;
                rrdeng_reader_window_trim(forward->reader, forward->pos.next);
                *released = time_ms;
                // Unit cadence and a bound successor are guaranteed by consume.
                if(bits == PROMQL_STALE_BITS && time_ms < until_ms) continue;
            }
            write_point(out, time_ms, bits);
            return NETDATA_PROMQL_OK;
        }
    }
    split_lower(cursor);
    if(cursor->pending_marker) {
        if(cursor->pending_marker_ms > until_ms) {
            cursor->to_ms = until_ms;
            return NETDATA_PROMQL_BEFORE_NEXT;
        }
        cursor->pending_marker = false;
        cursor_advance(cursor, &cursor->forward, cursor->pending_marker_next, 1);
        write_point(out, cursor->pending_marker_ms, PROMQL_STALE_BITS);
        cursor->to_ms = cursor->pending_marker_ms;
        return NETDATA_PROMQL_OK;
    }
    uint32_t status = project_next(cursor, forward, until_ms, false, control, out, error);
    if(status == NETDATA_PROMQL_OK || status == NETDATA_PROMQL_BEFORE_NEXT)
        bind_forward_page(cursor);
    if(status == NETDATA_PROMQL_OK) cursor->to_ms = out->time_ms;
    else if(status == NETDATA_PROMQL_BEFORE_NEXT) cursor->to_ms = until_ms;
    else if(status == NETDATA_PROMQL_END) cursor->to_ms = cursor->bounds.end_ms;
    return status;
}

static void forget_reader(PROMQL_CURSOR *cursor, uint32_t span) {
    RRDENG_READER *reader = cursor->spans[span].reader;
    if(cursor->from.reader_span == span) cursor->from.reader_span = UINT16_MAX;
    if(cursor->forward.reader == reader) {
        cursor->page_limit = 0;
        cursor->forward_page = (RRDENG_DEMAND_PAGE){0};
        cursor->forward_page_retained = false;
    }
    PROMQL_PROJECTION *projections[] = {&cursor->forward, &cursor->replay};
    for(size_t i = 0; i < sizeof(projections) / sizeof(projections[0]); i++) {
        if(projections[i]->reader == reader) {
            projections[i]->reader = NULL;
            projections[i]->pos.reader_span = UINT16_MAX;
        }
    }
}

static void start_replay(PROMQL_CURSOR *cursor) {
    // The lower anchor needs only the position. Readers belong to spans and
    // the initial visibility bound is constant for the lifetime of the cursor.
    split_lower(cursor);
    cursor->replay.pos = cursor->from;
    uint16_t span = cursor->from.reader_span;
    cursor->replay.reader = span == UINT16_MAX ? NULL : cursor->spans[span].reader;
    cursor->replay.wanted = cursor->forward.wanted;
    for(uint32_t i = 0; i < cursor->physical->span_count; i++) {
        if(cursor_anchor_pins(cursor) && cursor->spans[i].reader)
            rrdeng_reader_window_reset(cursor->spans[i].reader);
        cursor->spans[i].replay_open = false;
    }
}

// A visited gauge slot establishes the lower projection without reconstructing the discarded values.
static bool gauge_lower_after_point(const PROMQL_CURSOR *cursor, time_t first) {
    const PROMQL_PHYSICAL *physical = cursor->physical;
    const PROMQL_PROJECTION *forward = &cursor->forward;
    if(physical->incremental || physical->span_count != 1 || physical->spans[0].tier != 0 ||
       !cursor->forward_page_retained || !cursor->forward_page.data || !cursor->forward_page.cadence ||
       first <= physical->spans[0].first || first > physical->spans[0].last || first > cursor->last)
        return false;
    time_t previous = first - 1;
    return previous < forward->pos.next && previous >= cursor->forward_page.first && previous <= cursor->forward_page.last &&
        (previous - cursor->forward_page.first) % cursor->forward_page.cadence == 0;
}

static uint32_t cursor_release_to(PROMQL_CURSOR *cursor, int64_t from_ms, time_t first,
                                  const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    if(cursor->error_status) return cursor->error_status;
    if(from_ms <= cursor->from_ms) return NETDATA_PROMQL_OK;
    // At the immediate successor there is nothing left to replay or to examine.
    // Do not open the next page just to discard the current one.
    bool empty_window = from_ms > cursor->to_ms && before_timestamp(from_ms) == cursor->to_ms;
    if(!empty_window) flush_page_points(cursor);
    PROMQL_PHYSICAL *physical = cursor->physical;
    PROMQL_READ_FRAME frame;
    RRDENG_READ_OPERATION operation = {0};
    if(cursor->pending_marker && cursor->pending_marker_ms < from_ms) {
        // A stale marker below the new lower bound is discarded with its gap.
        cursor->pending_marker = false;
        cursor_advance(cursor, &cursor->forward, cursor->pending_marker_next, 1);
    }
    if(empty_window) {
        cursor->from = cursor->forward.pos;
    }
    else if(from_ms > cursor->to_ms) {
        // Fold up to the first unread successor. The point at from stays in the forward decoder.
        while(!cursor->forward.pos.ended) {
            PROMQL_SCALAR point;
            uint32_t status = project_next(cursor, &cursor->forward, before_timestamp(from_ms), false,
                                           control, &point, error);
            if(status == NETDATA_PROMQL_OK) continue;
            if(status == NETDATA_PROMQL_BEFORE_NEXT || status == NETDATA_PROMQL_END) break;
            return status;
        }
        cursor->to_ms = before_timestamp(from_ms);
        cursor->from = cursor->forward.pos;
    }
    else if(gauge_lower_after_point(cursor, first)) {
        cursor->from = cursor->forward.pos;
        cursor->from.next = first;
        cursor->from.ended = false;
    }
    else {
        // Folding the discarded prefix starts a new replay from the saved lower anchor.
        start_replay(cursor);
        while(!cursor->replay.pos.ended) {
            PROMQL_SCALAR point;
            uint32_t status = project_next(cursor, &cursor->replay, before_timestamp(from_ms), true, control,
                                           &point, error);
            if(status == NETDATA_PROMQL_OK) continue;
            if(status == NETDATA_PROMQL_END || status == NETDATA_PROMQL_BEFORE_NEXT) break;
            return status;
        }
        cursor->from = cursor->replay.pos;
    }
    // A coarse slot may end before the release. Never reopen those discarded seconds.
    cursor->from.next = MAX(cursor->from.next, first);
    // A sole reader keeps both anchors until close. Only a tier seam can transfer one.
    if(physical->span_count > 1) cursor_anchor_roles(cursor, first);
    for(uint32_t i = 0; i < physical->span_count; i++) {
        PROMQL_SPAN_STATE *span = &cursor->spans[i];
        if(!span->reader) continue;
        bool past_span = first > physical->spans[i].last + physical->spans[i].counter_boundary_s;
        if(empty_window && !past_span) {
            if(cursor->forward.reader == span->reader && cursor->forward_page_retained &&
               cursor->forward_page.last < first) {
                flush_page_points(cursor);
                cursor->page_limit = 0;
                cursor->forward_page = (RRDENG_DEMAND_PAGE){0};
                cursor->forward_page_retained = false;
            }
            rrdeng_reader_window_reset(span->reader);
            rrdeng_reader_window_trim(span->reader, first);
            span->replay_open = false;
            continue;
        }
        // Trimming consumed positions needs no read or accounting callback.
        if(!operation.context) operation = cursor_operation(cursor, &frame, control);
        if(past_span) {
            if(cursor->forward.reader == span->reader) flush_page_points(cursor);
            flush_span_work(cursor, span);
            RRDENG_READER *reader = span->reader;
            forget_reader(cursor, i);
            rrdeng_reader_close(reader, &operation);
            span->reader = NULL;
            span->replay_open = false;
            continue;
        }
        RRDENG_READ_ERROR failure = {0};
        if(!rrdeng_reader_window_release(span->reader, first, &operation, &failure))
            return reader_error(cursor, &frame, failure, error);
        flush_span_work(cursor, span);
    }
    cursor->from_ms = from_ms;
    cursor->replay_active = false;
    return NETDATA_PROMQL_OK;
}

static uint32_t cursor_release(void *context __maybe_unused, void *handle, int64_t from_ms,
                               const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    return cursor_release_to(handle, from_ms, promql_ceil_seconds(from_ms), control, error);
}

uint32_t promql_cursor_next_scalar(void *handle, int64_t until_ms, const netdata_promql_callback_control_t *control,
                                  int64_t *released, PROMQL_SCALAR *out, netdata_promql_bytes_t *error) {
    PROMQL_CURSOR *cursor = handle;
    for(;;) {
        uint32_t status = cursor_next_point(cursor, until_ms, control, out, error, released);
        if(status != NETDATA_PROMQL_OK) return status;
        // An exact stale endpoint still settles the scan without a successor probe.
        int64_t time = out->time_ms;
        if(!released || out->bits != PROMQL_STALE_BITS || time >= until_ms) return NETDATA_PROMQL_OK;
        if(*released == time) continue;
        status = cursor_release_to(cursor, time + 1, promql_ceil_seconds(time + 1), control, error);
        if(status != NETDATA_PROMQL_OK) return status;
        *released = time;
    }
}

static uint32_t cursor_next(void *context __maybe_unused, void *handle, int64_t until_ms,
                            const netdata_promql_callback_control_t *control, netdata_promql_point_t *out,
                            netdata_promql_bytes_t *error) {
    PROMQL_SCALAR scalar;
    int64_t *released = NULL;
    if(netdata_promql_point_release(control, &released) != NETDATA_PROMQL_OK) released = NULL;
    uint32_t status = promql_cursor_next_scalar(handle, until_ms, control, released, &scalar, error);
    if(status == NETDATA_PROMQL_OK) public_point(out, &scalar);
    return status;
}

static uint32_t cursor_window(void *context __maybe_unused, void *handle, int64_t first_ms,
                              const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    flush_page_points(cursor);
    if(first_ms < cursor->from_ms || first_ms > MAX(cursor->from_ms, cursor->to_ms))
        return promql_provider_error(cursor->physical->query->context, "window outside retained input", error);
    cursor->replay_active = true;
    start_replay(cursor);
    if(first_ms > cursor->to_ms) {
        // The new lower anchor is still unread after a release past to.
        cursor->replay.pos.ended = true;
        return NETDATA_PROMQL_OK;
    }
    time_t first = promql_ceil_seconds(first_ms);
    cursor->replay.wanted = first;
    const int64_t before = before_timestamp(first_ms);
    while(!cursor->replay.pos.ended) {
        PROMQL_SCALAR point;
        uint32_t status = project_next(cursor, &cursor->replay, before, true, control, &point, error);
        if(status == NETDATA_PROMQL_OK) continue;
        if(status == NETDATA_PROMQL_END || status == NETDATA_PROMQL_BEFORE_NEXT) break;
        return status;
    }
    if(!cursor->physical->incremental) cursor->replay.pos.next = MAX(cursor->replay.pos.next, first);
    return NETDATA_PROMQL_OK;
}

static uint32_t cursor_window_next(void *context __maybe_unused, void *handle, int64_t until_ms,
                                   const netdata_promql_callback_control_t *control,
                                   netdata_promql_point_t *out, netdata_promql_bytes_t *error) {
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    if(!cursor->replay_active)
        return promql_provider_error(cursor->physical->query->context, "window replay was not started", error);
    PROMQL_SCALAR scalar;
    uint32_t status = project_next(cursor, &cursor->replay, MIN(until_ms, cursor->to_ms), true, control, &scalar, error);
    if(status == NETDATA_PROMQL_OK) public_point(out, &scalar);
    if(status != NETDATA_PROMQL_OK && cursor_anchor_pins(cursor) && cursor->replay.reader) {
        rrdeng_reader_window_suspend(cursor->replay.reader);
        flush_span_work(cursor, &cursor->spans[cursor->replay.pos.reader_span]);
    }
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
    const netdata_promql_resource_callback_t resources = netdata_promql_accounted_resources;
    return (netdata_promql_provider_t){
        .header = {NETDATA_PROMQL_ABI_VERSION, sizeof(netdata_promql_provider_t)}, .context = context,
        .query_open = query_open, .query_close = query_close, .query_resources = resources,
        .selection_open = selection_open, .selection_close = selection_close, .selection_resources = resources,
        .selection_next = selection_next, .series_close = series_close, .series_resources = resources,
        .cursor_open = cursor_open, .cursor_close = cursor_close, .cursor_resources = resources,
        .cursor_next = cursor_next, .cursor_release = cursor_release,
        .cursor_window = cursor_window, .cursor_window_next = cursor_window_next,
        .query_tier_plan = set_tier_plan,
        .temporary_create = temporary_create, .temporary_read = temporary_read, .temporary_write = temporary_write,
        .temporary_resources = resources, .temporary_close = temporary_close,
    };
}
