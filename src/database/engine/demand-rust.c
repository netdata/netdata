// SPDX-License-Identifier: GPL-3.0-or-later
// The stored samples of a metric, for Rust. The contract of each function is in src/crates/netdata-agent/src/sys/storage.rs.

#include "database/rrd.h"
#include "demand.h"
#include "rrdengineapi.h"
#include "netdata-agent.h"

_Static_assert(ND_AGENT_SERIES_MAX_SPANS == RRDENG_READ_MAX_SPANS, "the room for the spans of a series differs");

struct rrdeng_series {
    uint32_t span_count, tiers;
    bool counter;
    METRIC *metrics[RRD_STORAGE_TIERS];
    RRDENG_READ_TIER_SPAN spans[RRDENG_READ_MAX_SPANS];
    // One for each tier. Published promises are linked by address until the series is closed.
    RRDENG_READ_PROMISE promises[];
};

struct rrdeng_series_group {
    RRDENG_SERIES_CURSOR *cursors;
    // A slot of a counter that was read and not added yet. The cursor takes it before any other one reads, so one place is enough.
    struct {
        const RRDENG_SERIES_CURSOR *cursor;
        STORAGE_POINT point;
        double origin;
        uint32_t span, position;
        bool replay;
    } held;
};

struct rrdeng_series_cursor {
    RRDENG_SERIES_GROUP *group;
    const RRDENG_SERIES *series;
    RRDENG_SERIES_CURSOR *prev, *next;
    time_t last;
    uint32_t ahead;
    bool only_ends, absolute;
    RRDENG_PEER_NOTE note;
    nd_agent_series_work_t closed;
    RRDENG_READER *readers[];
};

typedef struct {
    const nd_agent_poll_t *poll;
    RRDENG_SERIES_CURSOR *cursor;
} SERIES_READ;

static bool series_poll(void *context) {
    const nd_agent_poll_t *poll = ((const SERIES_READ *)context)->poll;
    return poll->go_on(poll->context);
}

// Bound metadata probes even if none of the open neighbours share this extent.
// Only the next forward span is speculative. Replay demands still use their exact recorded locations.
static void series_read_ahead(void *context, struct rrdeng_read_ahead *ahead) {
    RRDENG_SERIES_CURSOR *reading = ((const SERIES_READ *)context)->cursor, *peer = reading;
    for(size_t n = 0; n < MAX_PAGES_PER_EXTENT; n++) {
        const RRDENG_SERIES *series = peer->series;
        uint32_t i = peer->ahead;
        if(i < series->span_count) {
            const RRDENG_READ_TIER_SPAN *span = &series->spans[i];
            RRDENG_PEER_RANGE range = {
                .metric = series->metrics[span->tier], .promise = &series->promises[span->tier],
                .first = span->first, .last = span->last + span->counter_boundary_s, .note = &peer->note,
            };
            if(!rrdeng_read_ahead_offer(ahead, range, peer->readers[i], peer->last)) break;
        }
        peer = peer->next ? peer->next : peer->group->cursors;
        if(peer == reading) break;
    }
}

static inline RRDENG_READ_OPERATION series_operation(SERIES_READ *read) {
    return (RRDENG_READ_OPERATION){.context = read, .poll = series_poll, .read_ahead = read->cursor ? series_read_ahead : NULL};
}

static nd_agent_read_cause_t read_cause(RRDENG_READ_ERROR_CODE code) {
    switch(code) {
        case RRDENG_READ_CANCELLED: return ND_AGENT_READ_CAUSE_CANCELLED;
        case RRDENG_READ_IO: return ND_AGENT_READ_CAUSE_IO;
        case RRDENG_READ_EXTENT: return ND_AGENT_READ_CAUSE_EXTENT;
        case RRDENG_READ_CHECKSUM: return ND_AGENT_READ_CAUSE_CHECKSUM;
        case RRDENG_READ_DECOMPRESSION: return ND_AGENT_READ_CAUSE_DECOMPRESSION;
        case RRDENG_READ_DESCRIPTOR: return ND_AGENT_READ_CAUSE_DESCRIPTOR;
        case RRDENG_READ_PAYLOAD: return ND_AGENT_READ_CAUSE_PAYLOAD;
        case RRDENG_READ_EXPIRED: return ND_AGENT_READ_CAUSE_EXPIRED;
        case RRDENG_READ_OK: break;
    }
    return ND_AGENT_READ_CAUSE_UNKNOWN;
}

// Returns false, for the functions that report a failure so.
static NEVER_INLINE_COLD bool read_failed(RRDENG_READ_ERROR from, nd_agent_read_error_t *to) {
    *to = (nd_agent_read_error_t){
        .cause = read_cause(from.code), .system_errno = from.system_errno, .file = from.file, .block = from.block, .slot = from.slot,
    };
    return false;
}

static time_t to_time(int64_t value) {
    return (time_t)MAX(INT64_C(0), MIN(value, (int64_t)nd_time_t_max()));
}

// ----------------------------------------------------------------------------
// series

nd_agent_series_open_t nd_agent_series_open(RRDHOST *host, const uint8_t *uuid, const nd_agent_series_request_t *request,
                                            const nd_agent_poll_t *poll, RRDENG_SERIES **out, nd_agent_series_span_t *spans,
                                            uint32_t *count, nd_agent_read_error_t *error) {
    uint32_t tiers = RRD_STORAGE_TIERS;
    while(tiers && (host->db[tiers - 1].mode != RRD_DB_MODE_DBENGINE || !host->db[tiers - 1].si)) tiers--;
    RRDENG_SERIES *series = callocz(1, sizeof(*series) + tiers * sizeof(*series->promises));
    series->tiers = tiers;
    series->counter = request->counter;
    nd_uuid_t key;
    memcpy(key, uuid, sizeof(key));
    for(uint32_t tier = 0; tier < tiers; tier++) {
        if(host->db[tier].mode != RRD_DB_MODE_DBENGINE || !host->db[tier].si) continue;
        if(request->tier < 0 || tier == (uint32_t)request->tier)
            series->metrics[tier] = (METRIC *)rrdeng_metric_get_by_uuid(host->db[tier].si, &key);
    }
    const RRDENG_READ_RESOLUTION resolution = {
        .max_cadence = request->max_cadence, .last_evaluation = to_time(request->last_evaluation), .fine_tail = request->fine_tail,
    };
    SERIES_READ read = {.poll = poll};
    const RRDENG_READ_OPERATION operation = series_operation(&read);
    RRDENG_READ_ERROR failure;
    bool ok = rrdeng_read_freeze_tiers(series->metrics, tiers, series->promises, to_time(request->first), to_time(request->last),
                                       series->counter, request->max_cadence ? &resolution : NULL, series->spans, &series->span_count,
                                       &operation, &failure);
    if(!ok || !series->span_count) {
        nd_agent_series_close(series);
        if(ok) return ND_AGENT_SERIES_OPEN_NO_DATA;
        read_failed(failure, error);
        return ND_AGENT_SERIES_OPEN_FAILED;
    }
    for(uint32_t i = 0; i < series->span_count; i++) {
        const RRDENG_READ_TIER_SPAN *span = &series->spans[i];
        spans[i] = (nd_agent_series_span_t){
            .first = span->first, .last = span->last, .tier = span->tier, .boundary = span->counter_boundary_s,
            .cadence = series->promises[span->tier].cadence,
        };
    }
    *count = series->span_count;
    *out = series;
    return ND_AGENT_SERIES_OPEN_READY;
}

void nd_agent_series_close(RRDENG_SERIES *series) {
    for(uint32_t tier = 0; tier < series->tiers; tier++) {
        rrdeng_read_unfreeze_metric(&series->promises[tier]);
        if(series->metrics[tier]) rrdeng_metric_release((STORAGE_METRIC_HANDLE *)series->metrics[tier]);
    }
    freez(series);
}

// ----------------------------------------------------------------------------
// cursors

RRDENG_SERIES_GROUP *nd_agent_series_group_create(void) {
    return callocz(1, sizeof(RRDENG_SERIES_GROUP));
}

void nd_agent_series_group_free(RRDENG_SERIES_GROUP *group) {
    internal_fatal(group->cursors, "DBENGINE: a group is freed before its cursors");
    freez(group);
}

RRDENG_SERIES_CURSOR *nd_agent_series_cursor_create(RRDENG_SERIES_GROUP *group, const RRDENG_SERIES *series, int64_t last,
                                                    bool only_ends, bool absolute) {
    RRDENG_SERIES_CURSOR *cursor = callocz(1, sizeof(*cursor) + series->span_count * sizeof(*cursor->readers));
    cursor->group = group;
    cursor->series = series;
    cursor->last = to_time(last);
    cursor->only_ends = only_ends;
    cursor->absolute = absolute;
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(group->cursors, cursor, prev, next);
    return cursor;
}

static void add_reader_work(nd_agent_series_work_t *to, const RRDENG_READER *reader) {
    RRDENG_READER_WORK work = rrdeng_reader_work(reader);
    to->lookups += work.main_lookups;
    to->pages += work.pages;
    to->replayed += work.replay_points;
    to->codec_prefix += work.codec_prefix;
    to->counter_prefix += work.counter_prefix;
}

void nd_agent_series_cursor_free(RRDENG_SERIES_CURSOR *cursor) {
    DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(cursor->group->cursors, cursor, prev, next);
    for(uint32_t i = 0; i < cursor->series->span_count; i++)
        rrdeng_reader_close(cursor->readers[i], NULL);
    freez(cursor);
}

void nd_agent_series_cursor_ahead(RRDENG_SERIES_CURSOR *cursor, uint32_t span) {
    cursor->ahead = span;
}

void nd_agent_series_cursor_work(const RRDENG_SERIES_CURSOR *cursor, nd_agent_series_work_t *work) {
    *work = cursor->closed;
    for(uint32_t i = 0; i < cursor->series->span_count; i++)
        if(cursor->readers[i]) add_reader_work(work, cursor->readers[i]);
}

bool nd_agent_series_reader_open(RRDENG_SERIES_CURSOR *cursor, uint32_t span, const nd_agent_poll_t *poll, nd_agent_read_error_t *error) {
    internal_fatal(cursor->readers[span], "DBENGINE: the reader of a span is opened twice");
    const RRDENG_SERIES *series = cursor->series;
    const RRDENG_READ_TIER_SPAN *part = &series->spans[span];
    SERIES_READ read = {.poll = poll, .cursor = cursor};
    const RRDENG_READ_OPERATION operation = series_operation(&read);
    RRDENG_READ_ERROR failure;
    if(!rrdeng_reader_open(series->metrics[part->tier], &series->promises[part->tier], part->first,
                           part->last + part->counter_boundary_s, &operation, &cursor->readers[span], &failure))
        return read_failed(failure, error);
    if(cursor->only_ends) rrdeng_reader_window_anchor_pins(cursor->readers[span]);
    cursor->closed.readers++;
    return true;
}

void nd_agent_series_reader_close(RRDENG_SERIES_CURSOR *cursor, uint32_t span, const nd_agent_poll_t *poll) {
    SERIES_READ read = {.poll = poll, .cursor = cursor};
    const RRDENG_READ_OPERATION operation = series_operation(&read);
    RRDENG_READER *reader = cursor->readers[span];
    add_reader_work(&cursor->closed, reader);
    cursor->readers[span] = NULL;
    rrdeng_reader_close(reader, &operation);
}

void nd_agent_series_cursor_ends(RRDENG_SERIES_CURSOR *cursor, uint32_t first_span, uint32_t last_span) {
    for(uint32_t i = 0; i < cursor->series->span_count; i++)
        if(cursor->readers[i]) rrdeng_reader_window_roles(cursor->readers[i], i == first_span, i == last_span);
}

// ----------------------------------------------------------------------------
// forward

static void write_page(const RRDENG_DEMAND_PAGE *from, nd_agent_series_page_t *to) {
    *to = (nd_agent_series_page_t){
        .first = from->first, .last = from->last, .cadence = from->cadence, .entries = from->entries,
    };
}

nd_agent_series_next_t nd_agent_series_next_page(RRDENG_SERIES_CURSOR *cursor, uint32_t span, int64_t keep_from, const nd_agent_poll_t *poll,
                                                 nd_agent_series_page_t *page, nd_agent_read_error_t *error) {
    SERIES_READ read = {.poll = poll, .cursor = cursor};
    const RRDENG_READ_OPERATION operation = series_operation(&read);
    RRDENG_DEMAND_PAGE found;
    RRDENG_READ_ERROR failure;
    switch(rrdeng_reader_window_next(cursor->readers[span], to_time(keep_from), &operation, &found, &failure)) {
        case RRDENG_DEMAND_READY: write_page(&found, page); return ND_AGENT_SERIES_NEXT_PAGE;
        case RRDENG_DEMAND_GAP: write_page(&found, page); return ND_AGENT_SERIES_NEXT_GAP;
        case RRDENG_DEMAND_END: return ND_AGENT_SERIES_NEXT_END;
        case RRDENG_DEMAND_ERROR: break;
    }
    read_failed(failure, error);
    return ND_AGENT_SERIES_NEXT_FAILED;
}

bool nd_agent_series_front_page(const RRDENG_SERIES_CURSOR *cursor, uint32_t span, nd_agent_series_page_t *page) {
    const RRDENG_DEMAND_PAGE *front = rrdeng_reader_front_page(cursor->readers[span]);
    if(!front) return false;
    write_page(front, page);
    return true;
}

static ALWAYS_INLINE bool add_to_counter(double *counter, const STORAGE_POINT *point, bool native, bool absolute) {
    return native ? storage_counter_fold(counter, point, true) : storage_counter_fold_legacy(counter, point, absolute);
}

static NEVER_INLINE_COLD nd_agent_series_read_t add_failed(uint32_t position, nd_agent_read_error_t *error) {
    read_failed((RRDENG_READ_ERROR){.code = RRDENG_READ_PAYLOAD, .slot = position}, error);
    return ND_AGENT_SERIES_READ_ADD_FAILED;
}

static double point_mean(const STORAGE_POINT *point) {
    if(!point->count) return NAN;
    return point->count == 1 ? (double)point->sum : (double)point->sum / point->count;
}

static double value_of(const STORAGE_POINT *point) {
    const union { uint64_t bits; double value; } no_samples = {.bits = ND_AGENT_SERIES_NAN};
    return isnan(point->sum) ? NAN : point->count ? point_mean(point) : no_samples.value;
}

static bool is_single_value(uint32_t type) {
    return type == RRDENG_PAGE_TYPE_ARRAY_32BIT || type == RRDENG_PAGE_TYPE_GORILLA_32BIT;
}

// The slots after the last one that was read. Returns how many there are.
static uint32_t more_values(RRDENG_SERIES_CURSOR *cursor, uint32_t span, bool replay, uint32_t type, nd_agent_series_counter_t *counter,
                            double *values, uint32_t count) {
    RRDENG_READER *reader = cursor->readers[span];
    if(!counter && is_single_value(type)) return rrdeng_reader_more(reader, replay, count, values, NULL);
    STORAGE_POINT points[ND_AGENT_SERIES_MAX_VALUES];
    count = rrdeng_reader_more(reader, replay, count, NULL, points);
    bool native = rrdeng_page_type_is_counter(type);
    for(uint32_t i = 0; i < count; i++) {
        double before = counter ? counter->value : 0.0;
        if(counter && unlikely(!add_to_counter(&counter->value, &points[i], native, cursor->absolute))) {
            counter->value = before;
            rrdeng_reader_unread(reader, replay, count - i);
            return i;
        }
        values[i] = !counter ? value_of(&points[i]) : isnan(points[i].sum) ? NAN : counter->value;
    }
    return count;
}

static nd_agent_series_read_t count_slot(RRDENG_SERIES_CURSOR *cursor, uint32_t span, bool replay, uint32_t position,
                                         const STORAGE_POINT *point, double origin, nd_agent_series_counter_t *counter,
                                         const nd_agent_poll_t *poll, double *value, nd_agent_read_error_t *error) {
    RRDENG_READER *reader = cursor->readers[span];
    PGD *data = replay ? rrdeng_reader_window_page(reader) : rrdeng_reader_front_page(reader)->data;
    bool native = rrdeng_page_type_is_counter(pgd_type(data));
    if(unlikely(!counter->started)) {
        counter->value = 0.0;
        if(native) {
            SERIES_READ read = {.poll = poll, .cursor = cursor};
            const RRDENG_READ_OPERATION operation = series_operation(&read);
            RRDENG_READ_ERROR failure;
            if(!rrdeng_reader_check_origin(reader, position, origin, replay, &operation, &failure)) {
                read_failed(failure, error);
                return ND_AGENT_SERIES_READ_START_FAILED;
            }
            counter->value = origin;
        }
        counter->started = true;
    }
    if(unlikely(!add_to_counter(&counter->value, point, native, cursor->absolute)))
        return add_failed(position, error);
    *value = isnan(point->sum) ? NAN : counter->value;
    return ND_AGENT_SERIES_READ_SLOT;
}

static nd_agent_series_read_t write_slot(RRDENG_SERIES_CURSOR *cursor, uint32_t span, bool replay, uint32_t position,
                                         const STORAGE_POINT *point, double origin, nd_agent_series_counter_t *counter,
                                         const nd_agent_poll_t *poll, nd_agent_series_slot_t *slot, nd_agent_read_error_t *error) {
    *slot = (nd_agent_series_slot_t){
        .time = point->end_time_s, .value = NAN, .cadence = (uint32_t)(point->end_time_s - point->start_time_s),
        .state = isnan(point->sum) ? ND_AGENT_SLOT_STATE_EMPTY : ND_AGENT_SLOT_STATE_NUMBER,
    };
    if(counter) return count_slot(cursor, span, replay, position, point, origin, counter, poll, &slot->value, error);
    if(cursor->series->counter) {
        cursor->group->held.cursor = cursor;
        cursor->group->held.point = *point;
        cursor->group->held.origin = origin;
        cursor->group->held.span = span;
        cursor->group->held.position = position;
        cursor->group->held.replay = replay;
    }
    else slot->value = point_mean(point);
    return ND_AGENT_SERIES_READ_SLOT;
}

nd_agent_series_read_t nd_agent_series_values(RRDENG_SERIES_CURSOR *cursor, uint32_t span, uint32_t position, nd_agent_series_counter_t *counter,
                                              double *values, uint32_t *count, nd_agent_read_error_t *error) {
    RRDENG_READER *reader = cursor->readers[span];
    uint32_t type = pgd_type(rrdeng_reader_front_page(reader)->data);
    RRDENG_READ_ERROR failure;
    if(!counter && is_single_value(type)) {
        NETDATA_DOUBLE gauge;
        if(unlikely(!rrdeng_reader_gauge(reader, position, &gauge, &failure))) {
            read_failed(failure, error);
            return ND_AGENT_SERIES_READ_FAILED;
        }
        values[0] = (double)gauge;
    }
    else {
        STORAGE_POINT point;
        if(unlikely(!rrdeng_reader_point(reader, position, &point, NULL, &failure))) {
            read_failed(failure, error);
            return ND_AGENT_SERIES_READ_FAILED;
        }
        if(counter && unlikely(!add_to_counter(&counter->value, &point, rrdeng_page_type_is_counter(type), cursor->absolute)))
            return add_failed(position, error);
        values[0] = !counter ? value_of(&point) : isnan(point.sum) ? NAN : counter->value;
        if(isnan(point.sum)) *count = 1;
    }
    if(*count > 1) *count = 1 + more_values(cursor, span, false, type, counter, values + 1, *count - 1);
    return ND_AGENT_SERIES_READ_SLOT;
}

void nd_agent_series_unread(RRDENG_SERIES_CURSOR *cursor, uint32_t span, bool replay, uint32_t count) {
    rrdeng_reader_unread(cursor->readers[span], replay, count);
}

nd_agent_series_read_t nd_agent_series_slot(RRDENG_SERIES_CURSOR *cursor, uint32_t span, uint32_t position, nd_agent_series_counter_t *counter,
                                            const nd_agent_poll_t *poll, nd_agent_series_slot_t *slot, nd_agent_read_error_t *error) {
    STORAGE_POINT point;
    double origin = NAN;
    RRDENG_READ_ERROR failure;
    if(!rrdeng_reader_point_with_origin(cursor->readers[span], position, &point, &origin, &failure)) {
        read_failed(failure, error);
        return ND_AGENT_SERIES_READ_FAILED;
    }
    return write_slot(cursor, span, false, position, &point, origin, counter, poll, slot, error);
}

nd_agent_series_read_t nd_agent_series_take(RRDENG_SERIES_CURSOR *cursor, nd_agent_series_counter_t *counter, const nd_agent_poll_t *poll,
                                            double *value, nd_agent_read_error_t *error) {
    RRDENG_SERIES_GROUP *group = cursor->group;
    internal_fatal(group->held.cursor != cursor, "DBENGINE: a cursor does not hold a slot");
    group->held.cursor = NULL;
    return count_slot(cursor, group->held.span, group->held.replay, group->held.position, &group->held.point, group->held.origin,
                      counter, poll, value, error);
}

// ----------------------------------------------------------------------------
// replay and release

bool nd_agent_series_replay_reached(const RRDENG_SERIES_CURSOR *cursor, uint32_t span, int64_t time) {
    return rrdeng_reader_window_reached(cursor->readers[span], to_time(time));
}

bool nd_agent_series_replay_begin(RRDENG_SERIES_CURSOR *cursor, uint32_t span, int64_t first, int64_t last, const nd_agent_poll_t *poll,
                                  nd_agent_read_error_t *error) {
    SERIES_READ read = {.poll = poll, .cursor = cursor};
    const RRDENG_READ_OPERATION operation = series_operation(&read);
    RRDENG_READ_ERROR failure;
    return rrdeng_reader_window_begin(cursor->readers[span], to_time(first), to_time(last), &operation, &failure) ||
           read_failed(failure, error);
}

bool nd_agent_series_replay_extend(RRDENG_SERIES_CURSOR *cursor, uint32_t span, int64_t last, nd_agent_read_error_t *error) {
    RRDENG_READ_ERROR failure;
    return rrdeng_reader_window_extend(cursor->readers[span], to_time(last), &failure) || read_failed(failure, error);
}

nd_agent_series_read_t nd_agent_series_replay_next(RRDENG_SERIES_CURSOR *cursor, uint32_t span, nd_agent_series_counter_t *counter,
                                                   const nd_agent_poll_t *poll, nd_agent_series_slot_t *slot, double *values,
                                                   uint32_t *count, nd_agent_read_error_t *error) {
    SERIES_READ read = {.poll = poll, .cursor = cursor};
    const RRDENG_READ_OPERATION operation = series_operation(&read);
    RRDENG_READER *reader = cursor->readers[span];
    STORAGE_POINT point;
    double origin = NAN;
    RRDENG_READ_ERROR failure;
    RRDENG_DEMAND_STATUS status = rrdeng_reader_window_read_with_origin(reader, &point, &origin, &operation, &failure);
    if(status == RRDENG_DEMAND_ERROR) {
        read_failed(failure, error);
        return ND_AGENT_SERIES_READ_FAILED;
    }
    if(status == RRDENG_DEMAND_END) return ND_AGENT_SERIES_READ_END;
    if(rrdeng_reader_window_last_gap(reader) || !rrdeng_reader_window_page(reader)) {
        *count = 0;
        *slot = (nd_agent_series_slot_t){
            .time = point.end_time_s, .value = NAN, .cadence = (uint32_t)(point.end_time_s - point.start_time_s),
            .state = ND_AGENT_SLOT_STATE_HOLE,
        };
        return ND_AGENT_SERIES_READ_SLOT;
    }
    nd_agent_series_read_t result = write_slot(cursor, span, true, rrdeng_reader_window_position(reader), &point, origin, counter, poll, slot, error);
    if(result != ND_AGENT_SERIES_READ_SLOT || isnan(point.sum) || (cursor->series->counter && !counter)) *count = 0;
    if(*count) *count = more_values(cursor, span, true, pgd_type(rrdeng_reader_window_page(reader)), counter, values, *count);
    return result;
}

void nd_agent_series_replay_stop(RRDENG_SERIES_CURSOR *cursor, uint32_t span, bool keep_position) {
    if(keep_position) rrdeng_reader_window_suspend(cursor->readers[span]);
    else rrdeng_reader_window_reset(cursor->readers[span]);
}

bool nd_agent_series_release(RRDENG_SERIES_CURSOR *cursor, uint32_t span, int64_t first, const nd_agent_poll_t *poll,
                             nd_agent_read_error_t *error) {
    SERIES_READ read = {.poll = poll, .cursor = cursor};
    const RRDENG_READ_OPERATION operation = series_operation(&read);
    RRDENG_READ_ERROR failure;
    return rrdeng_reader_window_release(cursor->readers[span], to_time(first), &operation, &failure) || read_failed(failure, error);
}

void nd_agent_series_trim(RRDENG_SERIES_CURSOR *cursor, uint32_t span, int64_t first) {
    rrdeng_reader_window_trim(cursor->readers[span], to_time(first));
}
