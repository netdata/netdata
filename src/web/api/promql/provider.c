// SPDX-License-Identifier: GPL-3.0-or-later

#include "provider-internal.h"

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
    netdata_promql_status_t error_status;
    uint32_t page_limit, page_accounted;
    PROMQL_SPAN_STATE spans[];
} PROMQL_CURSOR;

static uint64_t double_bits(double value) {
    uint64_t bits;
    memcpy(&bits, &value, sizeof(bits));
    return bits;
}

netdata_promql_status_t promql_storage_error(PROMQL_PROVIDER *provider, RRDENG_READ_ERROR failure) {
    if(failure.code == RRDENG_READ_CANCELLED && provider->frame.interrupted != NETDATA_PROMQL_STATUS_OK)
        return provider->frame.interrupted;
    static const char *const causes[] = {"unknown", "cancelled", "I/O", "extent", "checksum", "decompression",
                                         "descriptor", "payload", "expired retention"};
    const char *cause = (unsigned)failure.code < sizeof(causes) / sizeof(causes[0]) ? causes[failure.code] : "unknown";
    snprintfz(provider->error, sizeof(provider->error) - 1, "dbengine %s error (file %u, block %u, slot %u, errno %d)",
              cause, failure.file, failure.block, failure.slot, failure.system_errno);
    return NETDATA_PROMQL_STATUS_FAILED;
}

static NEVER_INLINE_COLD netdata_promql_status_t reader_error(PROMQL_CURSOR *cursor, RRDENG_READ_ERROR failure) {
    if(!cursor->error_status) cursor->error_status = promql_storage_error(cursor->physical->provider, failure);
    return cursor->error_status;
}

static netdata_promql_status_t provider_open(void *context, const netdata_promql_read_t *read) {
    PROMQL_PROVIDER *provider = context;
    provider->read = *read;
    promql_read_limit(&provider->frame, read->timeout_us);
    provider->empty = !promql_storage_interval(read->bounds, &provider->first, &provider->last);
    return promql_read_status(&provider->frame);
}

static void provider_close(void *context) {
    PROMQL_PROVIDER *provider = context;
    internal_fatal(provider->used || provider->hosts, "PromQL query closed before its provider descendants");
    freez(provider->physical);
}

static void set_tier_plan(void *context, const netdata_promql_tier_plan_t *plan) {
    PROMQL_PROVIDER *provider = context;
    provider->resolution = (RRDENG_READ_RESOLUTION){
        .max_cadence = (uint32_t)MIN(plan->coarsest_ms / 1000, (int64_t)UINT32_MAX),
        .last_evaluation = (time_t)MAX(INT64_C(0), MIN(promql_floor_seconds(plan->last_evaluation_ms), (int64_t)nd_time_t_max())),
        .fine_tail = !plan->counter && !plan->average,
    };
    provider->resolution_counter = plan->counter;
    provider->resolution_average = plan->average;
}

static netdata_promql_status_t selection_open(void *context, const netdata_promql_matcher_t *matchers, size_t count,
                                              void **out) {
    PROMQL_PROVIDER *provider = context;
    netdata_promql_status_t status = promql_read_status(&provider->frame);
    if(status != NETDATA_PROMQL_STATUS_OK) return status;
    PROMQL_SELECTION *selection = callocz(1, sizeof(*selection));
    selection->provider = provider;
    selection->names_only = provider->read.names_only;
    for(size_t i = 0; selection->names_only && i < count; i++) {
        status = promql_read_status(&provider->frame);
        if(status != NETDATA_PROMQL_STATUS_OK) { promql_selection_destroy(selection); return status; }
        netdata_promql_bytes_t name = matchers[i].name;
        selection->names_only = name.len == sizeof("__name__") - 1 &&
            !memcmp(name.data, "__name__", sizeof("__name__") - 1);
    }
    promql_selection_prefilters(selection, matchers, count);
    *out = selection;
    return NETDATA_PROMQL_STATUS_OK;
}

static void selection_close(void *handle) {
    promql_selection_destroy(handle);
}

static netdata_promql_status_t selection_next(void *handle, netdata_promql_series_t *out) {
    PROMQL_SELECTION *selection = handle;
    netdata_promql_status_t status = promql_read_status(&selection->provider->frame);
    return status == NETDATA_PROMQL_STATUS_OK ? promql_metadata_next(selection, out) : status;
}

static void series_close(void *handle) {
    PROMQL_SERIES *series = handle;
    promql_physical_release(series->physical);
    freez(series);
}

static void projection_initialize(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection) {
    PROMQL_PHYSICAL *physical = cursor->physical;
    projection->pos.reader_span = UINT16_MAX;
    projection->pos.next = MIN(physical->provider->first, physical->span_count ? physical->spans[0].first : 0);
    projection->wanted = MAX(promql_ceil_seconds(cursor->bounds.start_ms), INT64_C(1));
    if(!physical->incremental) projection->pos.next = MAX(projection->pos.next, projection->wanted);
    projection->pos.ended = physical->provider->empty || projection->wanted > cursor->last;
}

static void cursor_advance(const PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection, time_t timestamp, uint32_t increment) {
    if(nd_time_t_add_compare(timestamp, increment, cursor->last) > 0) {
        projection->pos.next = cursor->last;
        projection->pos.ended = true;
    }
    else projection->pos.next = nd_time_t_add_saturating(timestamp, increment);
}

static netdata_promql_status_t cursor_open(void *handle, netdata_promql_bounds_t bounds, void **out) {
    const PROMQL_SERIES *series = handle;
    PROMQL_PHYSICAL *physical = series->physical;
    PROMQL_PROVIDER *provider = physical->provider;
    netdata_promql_status_t status = promql_read_status(&provider->frame);
    if(status != NETDATA_PROMQL_STATUS_OK) return status;
    size_t spans = physical->span_count;
    PROMQL_CURSOR *cursor = callocz(1, sizeof(*cursor) + spans * sizeof(*cursor->spans));
    cursor->physical = physical;
    cursor->bounds = bounds;
    cursor->last = (time_t)MAX(INT64_C(0), MIN(promql_floor_seconds(bounds.end_ms), (int64_t)provider->last));
    cursor->from_ms = bounds.start_ms;
    cursor->to_ms = bounds.start_ms;
    projection_initialize(cursor, &cursor->forward);
    cursor->from = cursor->forward.pos;
    cursor->replay = cursor->forward;
    physical->references++;
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(provider->cursors, cursor, prev, next);
    if(provider->read.count_selection) promql_provider_count(provider, &provider->usage.selection.cursors_opened, 1);
    *out = cursor;
    return NETDATA_PROMQL_STATUS_OK;
}

static void flush_span_work(PROMQL_CURSOR *cursor, PROMQL_SPAN_STATE *span) {
    PROMQL_PROVIDER *provider = cursor->physical->provider;
    if(!span->reader || !provider->read.count_selection) return;
    netdata_promql_selection_usage_t *usage = &provider->usage.selection;
    RRDENG_READER_WORK current = rrdeng_reader_work(span->reader), flushed = span->flushed;
    promql_provider_count(provider, &usage->cache_lookups, current.main_lookups - flushed.main_lookups);
    promql_provider_count(provider, &usage->acquired_pages, current.pages - flushed.pages);
    promql_provider_count(provider, &usage->replay_points, current.replay_points - flushed.replay_points);
    promql_provider_count(provider, &usage->codec_prefix, current.codec_prefix - flushed.codec_prefix);
    promql_provider_count(provider, &usage->counter_prefix, current.counter_prefix - flushed.counter_prefix);
    span->flushed = current;
}

static void count_page_points(PROMQL_CURSOR *cursor, uint32_t count) {
    PROMQL_PROVIDER *provider = cursor->physical->provider;
    promql_provider_count(provider, &provider->usage.points[cursor->physical->spans[0].tier], count);
    if(cursor->physical->incremental)
        promql_provider_count(provider, &provider->usage.reconstruction_points, count);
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
    DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(cursor->physical->provider->cursors, cursor, prev, next);
    flush_page_points(cursor);
    for(uint32_t i = 0; i < cursor->physical->span_count; i++) {
        flush_span_work(cursor, &cursor->spans[i]);
        rrdeng_reader_close(cursor->spans[i].reader, NULL);
    }
    promql_physical_release(cursor->physical);
}

static void cursor_close(void *handle) {
    PROMQL_CURSOR *cursor = handle;
    cursor_destroy(cursor);
    freez(cursor);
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
    return cursor->physical->provider->anchor_pins;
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
                              const RRDENG_READ_OPERATION *operation) {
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
    RRDENG_READ_ERROR failure = {0};
    if(!rrdeng_reader_open(cursor->physical->metrics[span->tier], &cursor->physical->promises[span->tier],
                           span->first, span->last + span->counter_boundary_s, operation,
                           &cursor->spans[index].reader, &failure)) {
        reader_error(cursor, failure);
        return false;
    }
    if(cursor_anchor_pins(cursor)) {
        rrdeng_reader_window_anchor_pins(cursor->spans[index].reader);
        cursor_anchor_roles(cursor, projection_keep_from(cursor));
    }
    projection->reader = cursor->spans[index].reader;
    PROMQL_PROVIDER *provider = cursor->physical->provider;
    if(provider->read.count_selection) promql_provider_count(provider, &provider->usage.selection.readers_opened, 1);
    return true;
}

// Only positions at or after the permanent lower bound may stay retained.
static time_t projection_keep_from(const PROMQL_CURSOR *cursor) {
    return (time_t)MAX(INT64_C(1), promql_ceil_seconds(cursor->from_ms));
}

static uint64_t gauge_bits(NETDATA_DOUBLE sum, uint32_t count) {
    if(isnan(sum)) return PROMQL_STALE_BITS;
    if(count == 1) return double_bits(sum);
    return double_bits(count ? (double)sum / count : NAN);
}

static inline uint8_t counter_page_kind(const RRDENG_DEMAND_PAGE *page, const PROMQL_PROVIDER *provider) {
    if(rrdeng_page_type_is_counter(pgd_type(page->data))) return PAGE_COUNTER_NATIVE;
    return provider->read.absolute ? PAGE_COUNTER_LEGACY_ABSOLUTE : PAGE_COUNTER_LEGACY;
}

static inline bool counter_bits(PROMQL_PROJECTION *projection, const STORAGE_POINT *point,
                                uint8_t kind, uint64_t *bits) {
    bool valid = kind == PAGE_COUNTER_NATIVE ? storage_counter_fold(&projection->pos.counter, point, true) :
                 storage_counter_fold_legacy(&projection->pos.counter, point, kind == PAGE_COUNTER_LEGACY_ABSOLUTE);
    if(!valid) return false;
    *bits = isnan(point->sum) ? PROMQL_STALE_BITS : double_bits(projection->pos.counter);
    return true;
}

static bool projection_sample(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection,
                              const RRDENG_DEMAND_PAGE *page, uint32_t position,
                              const STORAGE_POINT *point, double origin, bool replay,
                              const RRDENG_READ_OPERATION *operation, uint64_t *bits) {
    PROMQL_PHYSICAL *physical = cursor->physical;
    if(!physical->incremental) {
        *bits = gauge_bits(point->sum, point->count);
        return true;
    }
    PROMQL_PROVIDER *provider = physical->provider;
    if(!page->data && isnan(point->sum)) {
        *bits = PROMQL_STALE_BITS;
        return true;
    }
    uint8_t kind = counter_page_kind(page, provider);
    if(!projection->pos.projection_started) {
        physical->anchored = kind == PAGE_COUNTER_NATIVE;
        physical->basis_selected = true;
        projection->pos.counter = 0.0;
        if(physical->anchored) {
            RRDENG_READ_ERROR failure = {0};
            if(!rrdeng_reader_check_origin(projection->reader, position, origin, replay, operation, &failure)) {
                reader_error(cursor, failure);
                return false;
            }
            projection->pos.counter = origin;
        }
        projection->pos.projection_started = true;
    }
    bool valid = counter_bits(projection, point, kind, bits);
    promql_provider_count(provider, &provider->usage.reconstruction_points, 1);
    if(!valid) {
        reader_error(cursor, (RRDENG_READ_ERROR){.code = RRDENG_READ_PAYLOAD, .slot = position});
        return false;
    }
    return true;
}

static int64_t before_timestamp(int64_t value) {
    return value == INT64_MIN ? INT64_MIN : value - 1;
}

static void write_point(netdata_promql_sample_t *out, int64_t time_ms, uint64_t bits) {
    *out = (netdata_promql_sample_t){.time_ms = time_ms, .value_bits = bits};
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
                RRDENG_PEER_RANGE range = {
                    .metric = p->metrics[span->tier], .promise = &p->promises[span->tier],
                    .first = span->first, .last = span->last + span->counter_boundary_s,
                };
                if(!rrdeng_read_ahead_offer(ahead, range, peer->spans[i].reader, peer->last)) break;
            }
        }
        peer = peer->next ? peer->next : p->provider->cursors;
        if(peer == frame->cursor) break;
    }
}

static RRDENG_READ_OPERATION cursor_operation(PROMQL_CURSOR *cursor) {
    PROMQL_READ_FRAME *frame = &cursor->physical->provider->frame;
    RRDENG_READ_OPERATION operation = promql_read_operation(frame);
    frame->cursor = cursor;
    operation.read_ahead = cursor_read_ahead;
    return operation;
}

static netdata_promql_status_t project_next(PROMQL_CURSOR *cursor, PROMQL_PROJECTION *projection, int64_t until_ms,
                                            bool replay, netdata_promql_sample_t *out) {
    if(cursor->error_status) return cursor->error_status;
    if(!replay) {
        flush_page_points(cursor);
        cursor->page_limit = 0;
    }
    PROMQL_PHYSICAL *physical = cursor->physical;
    PROMQL_PROVIDER *provider = physical->provider;
    RRDENG_READ_OPERATION operation = cursor_operation(cursor);
    while(!projection->pos.ended) {
        if(replay && projection->pos.next > promql_floor_seconds(until_ms))
            return NETDATA_PROMQL_STATUS_END;
        uint32_t span_index = projection_span(physical, projection);
        if(span_index == physical->span_count) return NETDATA_PROMQL_STATUS_END;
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
            if(!projection_reader(cursor, projection, span_index, &operation))
                return cursor->error_status;
            RRDENG_READ_ERROR failure = {0};
            rrdeng_reader_window_reset(retained->reader);
            retained->replay_open = false;
            if(!rrdeng_reader_window_begin(retained->reader, read_at, read_at, &operation, &failure))
                return reader_error(cursor, failure);
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            RRDENG_DEMAND_STATUS status = rrdeng_reader_window_read_with_origin(retained->reader, &point, capture, &operation, &failure);
            if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, failure);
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
                return NETDATA_PROMQL_STATUS_END;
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
            if(!projection_sample(cursor, projection, &page, position, &point, origin, true, &operation, &bits))
                return cursor->error_status;
            rrdeng_reader_window_reset(retained->reader);
            flush_span_work(cursor, retained);
            cursor_advance(cursor, projection, read_at, 1);
            if(read_at < projection->wanted) continue;
            write_point(out, (int64_t)read_at * 1000, bits);
            return NETDATA_PROMQL_STATUS_OK;
        }
        if(replay && !boundary) {
            if(read_at > cursor->last || read_at > promql_floor_seconds(until_ms)) return NETDATA_PROMQL_STATUS_END;
            if(!projection_reader(cursor, projection, span_index, &operation))
                return cursor->error_status;
            PROMQL_SPAN_STATE *owner_span = &cursor->spans[span_index];
            RRDENG_READ_ERROR failure = {0};
            time_t last = MIN(span.last, MIN(cursor->last, promql_floor_seconds(until_ms)));
            if(!owner_span->replay_open) {
                if(!rrdeng_reader_window_begin(projection->reader, read_at, last, &operation, &failure))
                    return reader_error(cursor, failure);
                owner_span->replay_open = true;
            }
            else if(!rrdeng_reader_window_extend(projection->reader, last, &failure))
                return reader_error(cursor, failure);
            STORAGE_POINT point;
            RRDENG_DEMAND_STATUS status = rrdeng_reader_window_read_with_origin(projection->reader, &point, capture, &operation, &failure);
            if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, failure);
            if(status == RRDENG_DEMAND_END) {
                // The active decoder reached its current window end. A later larger bound extends it.
                if(last < span.last)
                    return NETDATA_PROMQL_STATUS_END;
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
            if(!projection_sample(cursor, projection, &page, position, &point, origin, true, &operation, &bits))
                return cursor->error_status;
            cursor_advance(cursor, projection, point.end_time_s, 1);
            if(point.end_time_s < projection->wanted) continue;
            write_point(out, (int64_t)point.end_time_s * 1000, bits);
            return NETDATA_PROMQL_STATUS_OK;
        }

        if(!boundary) {
            projection->pos.next = read_at;
            if(read_at > cursor->last) break;
        }
        if(!projection_reader(cursor, projection, span_index, &operation))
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
        if(status == RRDENG_DEMAND_ERROR) return reader_error(cursor, failure);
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
                        return NETDATA_PROMQL_STATUS_BEFORE_NEXT;
                    }
                    cursor_advance(cursor, projection, MIN(page.last, span.last), 1);
                    write_point(out, (int64_t)marker * 1000, PROMQL_STALE_BITS);
                    return NETDATA_PROMQL_STATUS_OK;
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
        if(new_page) promql_provider_count(provider, &provider->usage.pages[span.tier], 1);
        uint32_t position = read_at > page.first ? (uint32_t)page_position(&page, read_at) : 0;
        STORAGE_POINT point;
        if(boundary) {
            bool exact = position < page.entries && page.cadence == physical->promises[span.tier].cadence &&
                         page.first + (time_t)position * page.cadence == read_at;
            if(exact) {
                if(!rrdeng_reader_point_with_origin(projection->reader, position, &point, capture, &failure))
                    return reader_error(cursor, failure);
                promql_provider_count(provider, &provider->usage.points[span.tier], 1);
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
            return NETDATA_PROMQL_STATUS_BEFORE_NEXT;
        if(boundary)
            projection->pos.checked_boundary = span_index + 1;
        else {
            // Cancellation is checked per row and page. Validate the payload at each slot.
            if(!rrdeng_reader_point_with_origin(projection->reader, position, &point, capture, &failure))
                return reader_error(cursor, failure);
            promql_provider_count(provider, &provider->usage.points[span.tier], 1);
        }
        uint64_t bits;
        if(!projection_sample(cursor, projection, &page, position, &point, origin, false, &operation, &bits))
            return cursor->error_status;
        cursor_advance(cursor, projection, timestamp, 1);
        if(new_page) flush_span_work(cursor, &cursor->spans[span_index]);
        if(timestamp < projection->wanted) continue;
        write_point(out, (int64_t)timestamp * 1000, bits);
        return NETDATA_PROMQL_STATUS_OK;
    }
    return NETDATA_PROMQL_STATUS_END;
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
        cursor->page_kind = counter_page_kind(page, physical->provider);
    else {
        uint32_t type = pgd_type(page->data);
        cursor->page_kind = type == RRDENG_PAGE_TYPE_ARRAY_32BIT || type == RRDENG_PAGE_TYPE_GORILLA_32BIT
                                ? PAGE_GAUGE_PACKED : PAGE_GAUGE;
    }
    cursor->page_accounted = position;
    cursor->page_limit = limit;
}

// Save the lower projection, including the counter basis, before the first retained successor.
static inline void split_lower(PROMQL_CURSOR *cursor) {
    if(cursor->from.reader_span == FROM_FORWARD)
        cursor->from = cursor->forward.pos;
}

// Reads forward to the first point at or after from_ms, which stays unread, and starts every later replay there.
static netdata_promql_status_t skip_to(PROMQL_CURSOR *cursor, int64_t from_ms) {
    while(!cursor->forward.pos.ended) {
        netdata_promql_sample_t point;
        netdata_promql_status_t status = project_next(cursor, &cursor->forward, before_timestamp(from_ms), false, &point);
        if(status == NETDATA_PROMQL_STATUS_OK) continue;
        if(status == NETDATA_PROMQL_STATUS_BEFORE_NEXT || status == NETDATA_PROMQL_STATUS_END) break;
        return status;
    }
    cursor->from = cursor->forward.pos;
    // A coarse slot may end before from_ms. Never reopen those discarded seconds.
    cursor->from.next = MAX(cursor->from.next, (time_t)promql_ceil_seconds(from_ms));
    return NETDATA_PROMQL_STATUS_OK;
}

static netdata_promql_status_t cursor_next_point(PROMQL_CURSOR *cursor, int64_t until_ms, int64_t *released,
                                                 netdata_promql_sample_t *out) {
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
                return NETDATA_PROMQL_STATUS_BEFORE_NEXT;
            }
            // A packed gauge has one value and its timestamp is already known.
            STORAGE_POINT point;
            RRDENG_READ_ERROR failure;
            bool packed = cursor->page_kind == PAGE_GAUGE_PACKED;
            bool valid = packed ? rrdeng_reader_gauge(forward->reader, (uint32_t)position, &point.sum, &failure)
                                : rrdeng_reader_point(forward->reader, (uint32_t)position, &point, NULL, &failure);
            if(!valid) {
                flush_page_points(cursor);
                return reader_error(cursor, failure);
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
                return reader_error(cursor, failure);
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
            return NETDATA_PROMQL_STATUS_OK;
        }
    }
    split_lower(cursor);
    // All cursors of a counter start at the same sample, so that they count alike. One with a later start of its own
    // must leave that part behind, because its readers retain nothing of it.
    if(cursor->from.next < forward->wanted) {
        netdata_promql_status_t status = skip_to(cursor, cursor->from_ms);
        if(status != NETDATA_PROMQL_STATUS_OK) return status;
    }
    if(cursor->pending_marker) {
        if(cursor->pending_marker_ms > until_ms) {
            cursor->to_ms = until_ms;
            return NETDATA_PROMQL_STATUS_BEFORE_NEXT;
        }
        cursor->pending_marker = false;
        cursor_advance(cursor, &cursor->forward, cursor->pending_marker_next, 1);
        write_point(out, cursor->pending_marker_ms, PROMQL_STALE_BITS);
        cursor->to_ms = cursor->pending_marker_ms;
        return NETDATA_PROMQL_STATUS_OK;
    }
    netdata_promql_status_t status = project_next(cursor, forward, until_ms, false, out);
    if(status == NETDATA_PROMQL_STATUS_OK || status == NETDATA_PROMQL_STATUS_BEFORE_NEXT)
        bind_forward_page(cursor);
    if(status == NETDATA_PROMQL_STATUS_OK) cursor->to_ms = out->time_ms;
    else if(status == NETDATA_PROMQL_STATUS_BEFORE_NEXT) cursor->to_ms = until_ms;
    else if(status == NETDATA_PROMQL_STATUS_END) cursor->to_ms = cursor->bounds.end_ms;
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

static netdata_promql_status_t cursor_release(void *handle, int64_t from_ms) {
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    if(from_ms <= cursor->from_ms) return NETDATA_PROMQL_STATUS_OK;
    // At the immediate successor there is nothing left to replay or to examine.
    // Do not open the next page just to discard the current one.
    bool empty_window = from_ms > cursor->to_ms && before_timestamp(from_ms) == cursor->to_ms;
    if(!empty_window) flush_page_points(cursor);
    PROMQL_PHYSICAL *physical = cursor->physical;
    time_t first = promql_ceil_seconds(from_ms);
    if(cursor->pending_marker && cursor->pending_marker_ms < from_ms) {
        // A stale marker below the new lower bound is discarded with its gap.
        cursor->pending_marker = false;
        cursor_advance(cursor, &cursor->forward, cursor->pending_marker_next, 1);
    }
    if(empty_window) {
        cursor->from = cursor->forward.pos;
    }
    else if(from_ms > cursor->to_ms) {
        netdata_promql_status_t status = skip_to(cursor, from_ms);
        if(status != NETDATA_PROMQL_STATUS_OK) return status;
        cursor->to_ms = before_timestamp(from_ms);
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
            netdata_promql_sample_t point;
            netdata_promql_status_t status = project_next(cursor, &cursor->replay, before_timestamp(from_ms), true, &point);
            if(status == NETDATA_PROMQL_STATUS_OK) continue;
            if(status == NETDATA_PROMQL_STATUS_END || status == NETDATA_PROMQL_STATUS_BEFORE_NEXT) break;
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
        // Trimming consumed positions needs no read.
        RRDENG_READ_OPERATION operation = cursor_operation(cursor);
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
            return reader_error(cursor, failure);
        flush_span_work(cursor, span);
    }
    cursor->from_ms = from_ms;
    cursor->replay_active = false;
    return NETDATA_PROMQL_STATUS_OK;
}

static netdata_promql_status_t cursor_next(void *handle, int64_t until_ms, int64_t *released,
                                           netdata_promql_sample_t *out) {
    PROMQL_CURSOR *cursor = handle;
    for(;;) {
        netdata_promql_status_t status = cursor_next_point(cursor, until_ms, released, out);
        if(status != NETDATA_PROMQL_STATUS_OK) return status;
        // An exact stale endpoint still settles the scan without a successor probe.
        int64_t time = out->time_ms;
        if(!released || out->value_bits != PROMQL_STALE_BITS || time >= until_ms) return NETDATA_PROMQL_STATUS_OK;
        if(*released == time) continue;
        status = cursor_release(cursor, time + 1);
        if(status != NETDATA_PROMQL_STATUS_OK) return status;
        *released = time;
    }
}

static netdata_promql_status_t cursor_window(void *handle, int64_t first_ms) {
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    flush_page_points(cursor);
    if(first_ms < cursor->from_ms || first_ms > MAX(cursor->from_ms, cursor->to_ms))
        return promql_provider_error(cursor->physical->provider, "window outside retained input");
    cursor->replay_active = true;
    start_replay(cursor);
    if(first_ms > cursor->to_ms) {
        // The new lower anchor is still unread after a release past to.
        cursor->replay.pos.ended = true;
        return NETDATA_PROMQL_STATUS_OK;
    }
    time_t first = promql_ceil_seconds(first_ms);
    cursor->replay.wanted = first;
    const int64_t before = before_timestamp(first_ms);
    while(!cursor->replay.pos.ended) {
        netdata_promql_sample_t point;
        netdata_promql_status_t status = project_next(cursor, &cursor->replay, before, true, &point);
        if(status == NETDATA_PROMQL_STATUS_OK) continue;
        if(status == NETDATA_PROMQL_STATUS_END || status == NETDATA_PROMQL_STATUS_BEFORE_NEXT) break;
        return status;
    }
    if(!cursor->physical->incremental) cursor->replay.pos.next = MAX(cursor->replay.pos.next, first);
    return NETDATA_PROMQL_STATUS_OK;
}

static netdata_promql_status_t cursor_window_next(void *handle, int64_t until_ms, netdata_promql_sample_t *out) {
    PROMQL_CURSOR *cursor = handle;
    if(cursor->error_status) return cursor->error_status;
    if(!cursor->replay_active)
        return promql_provider_error(cursor->physical->provider, "window replay was not started");
    netdata_promql_status_t status = project_next(cursor, &cursor->replay, MIN(until_ms, cursor->to_ms), true, out);
    if(status != NETDATA_PROMQL_STATUS_OK && cursor_anchor_pins(cursor) && cursor->replay.reader) {
        rrdeng_reader_window_suspend(cursor->replay.reader);
        flush_span_work(cursor, &cursor->spans[cursor->replay.pos.reader_span]);
    }
    return status == NETDATA_PROMQL_STATUS_BEFORE_NEXT ? NETDATA_PROMQL_STATUS_END : status;
}

static netdata_promql_bytes_t failure_text(void *context) {
    return promql_bytes(((PROMQL_PROVIDER *)context)->error);
}

static const netdata_promql_usage_t *usage(void *context) {
    return &((PROMQL_PROVIDER *)context)->usage;
}

netdata_promql_reader_t promql_provider(PROMQL_PROVIDER *provider) {
    return (netdata_promql_reader_t){
        .context = provider,
        .open = provider_open, .close = provider_close, .tier_plan = set_tier_plan,
        .selection_open = selection_open, .selection_close = selection_close, .selection_next = selection_next,
        .series_close = series_close,
        .cursor_open = cursor_open, .cursor_close = cursor_close,
        .cursor_next = cursor_next, .cursor_release = cursor_release,
        .cursor_window = cursor_window, .cursor_window_next = cursor_window_next,
        .describe = promql_metadata_describe, .failure = failure_text, .usage = usage,
    };
}
