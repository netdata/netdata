// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_DBENGINE_DEMAND_H
#define NETDATA_DBENGINE_DEMAND_H

#include "rrdengine.h"

#ifdef __cplusplus
extern "C" {
#endif

#define RRDENG_READ_MAX_SPANS (2 * RRD_STORAGE_TIERS - 1)

typedef struct { time_t first, last; } RRDENG_READ_INTERVAL;
typedef struct {
    time_t first, last;
    uint32_t tier;
    // Extra promised seconds to the one coarse endpoint that can cover a counter handoff.
    uint32_t counter_boundary_s;
} RRDENG_READ_TIER_SPAN;
typedef struct {
    uint32_t max_cadence;
    time_t last_evaluation;
    bool fine_tail;
} RRDENG_READ_RESOLUTION;

typedef struct rrdeng_read_promise {
    struct rrdeng_read_promise *prev, *next;
    METRIC *metric;
    nd_uuid_t uuid;
    time_t first, last;
    RRDENG_READ_INTERVAL required[RRDENG_READ_MAX_SPANS];
    uint32_t required_count;
    uint32_t cadence;
    bool expired, check_cadence;
} RRDENG_READ_PROMISE;

typedef enum { RRDENG_DEMAND_READY, RRDENG_DEMAND_GAP, RRDENG_DEMAND_END, RRDENG_DEMAND_ERROR } RRDENG_DEMAND_STATUS;

typedef struct {
    PGD *data;
    time_t first, last;
    // On GAP, first..last has no endpoints and cadence belongs to the following page.
    uint32_t cadence, entries;
} RRDENG_DEMAND_PAGE;

typedef struct rrdeng_reader RRDENG_READER;
typedef struct {
    uint64_t main_lookups, pages, replay_points, codec_prefix, counter_prefix;
} RRDENG_READER_WORK;
RRDENG_READER_WORK rrdeng_reader_work(const RRDENG_READER *reader);

bool rrdeng_read_freeze_metric(METRIC *metric, RRDENG_READ_PROMISE *promise, time_t first, time_t last);
bool rrdeng_read_freeze_tiers(METRIC *const *metrics, uint32_t tiers, RRDENG_READ_PROMISE *promises,
                            time_t first, time_t last, bool counter, const RRDENG_READ_RESOLUTION *resolution,
                            RRDENG_READ_TIER_SPAN *spans, uint32_t *count,
                            const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
// Check recorded intervals without loading extents. A handoff also needs a common endpoint.
bool rrdeng_read_check_cadence(RRDENG_READ_PROMISE *promise, time_t first, time_t last, bool need_endpoint,
                               const RRDENG_READ_OPERATION *operation, bool *matches, RRDENG_READ_ERROR *error);
// Register the proposed spans under the registry locks. Descriptor checks run after those locks are released.
bool rrdeng_read_freeze_tier_spans(METRIC *const *metrics, uint32_t tiers, RRDENG_READ_PROMISE *promises,
                                  time_t first, time_t last, bool counter, const RRDENG_READ_RESOLUTION *resolution,
                                  RRDENG_READ_TIER_SPAN *spans, uint32_t *count);
bool rrdeng_read_plan_tiers(RRDENG_READ_PROMISE *promises, uint32_t tiers, time_t first, time_t last,
                          RRDENG_READ_TIER_SPAN *spans, uint32_t *count);
void rrdeng_read_unfreeze_metric(RRDENG_READ_PROMISE *promise);
bool rrdeng_read_promise_valid(const RRDENG_READ_PROMISE *promise);
void rrdeng_read_expire_metric_unsafe(METRIC *metric, time_t first, time_t last);
void rrdeng_read_expire_file(struct rrdengine_datafile *datafile);

static inline bool rrdeng_read_promise_overlaps(const RRDENG_READ_PROMISE *promise, time_t first, time_t last) {
    for(uint32_t i = 0; i < promise->required_count; i++)
        if(promise->required[i].first <= last && promise->required[i].last >= first)
            return true;
    return false;
}

typedef struct rrdeng_read_group RRDENG_READ_GROUP;
typedef struct {
    METRIC *metric;
    const RRDENG_READ_PROMISE *promise;
    time_t first, last;
} RRDENG_GROUP_RANGE;

// An unopened peer borrows its frozen range. An open peer also supplies its scan position.
// The metric must stay acquired until the calling read returns.
bool rrdeng_read_ahead_offer(struct rrdeng_read_ahead *ahead, RRDENG_GROUP_RANGE range,
                             const RRDENG_READER *active, time_t through);

typedef struct {
    size_t member;
    RRDENG_READER *reader;
    RRDENG_DEMAND_PAGE page;
    // Inclusive part of this page or gap inside the member's range, beyond its previous delivery.
    time_t first, last;
    // A terminal notification without a page has zero times and no samples.
    bool member_end;
} RRDENG_GROUP_PAGE;

typedef struct rrdeng_group_work {
    uint64_t extents_submitted, pages_submitted, largest_batch;
    uint64_t decompressions, compressed_bytes, file_reads, read_bytes;
    uint64_t ahead_searches, ahead_selected, ahead_inserted, ahead_cache_bytes;
} RRDENG_GROUP_WORK;

// Submit the whole roster. Each call returns one member's next page or gap.
// Page and reader are borrowed until next or close. Point at the clipped interval only.
bool rrdeng_read_group_open(const RRDENG_GROUP_RANGE *ranges, size_t count,
                           const RRDENG_READ_OPERATION *operation, RRDENG_READ_GROUP **out, RRDENG_READ_ERROR *error);
RRDENG_DEMAND_STATUS rrdeng_read_group_next(RRDENG_READ_GROUP *group, const RRDENG_READ_OPERATION *operation,
                                           RRDENG_GROUP_PAGE *out, RRDENG_READ_ERROR *error);
RRDENG_GROUP_WORK rrdeng_read_group_work(const RRDENG_READ_GROUP *group);
RRDENG_READER_WORK rrdeng_read_group_member_work(const RRDENG_READ_GROUP *group, size_t member);
void rrdeng_read_group_close(RRDENG_READ_GROUP *group, const RRDENG_READ_OPERATION *operation);

bool rrdeng_reader_open(METRIC *metric, const RRDENG_READ_PROMISE *promise,
                       time_t first, time_t last, const RRDENG_READ_OPERATION *operation,
                       RRDENG_READER **reader, RRDENG_READ_ERROR *error);
RRDENG_DEMAND_STATUS rrdeng_reader_acquire(RRDENG_READER *reader, time_t minimum,
                       const RRDENG_READ_OPERATION *operation, RRDENG_DEMAND_PAGE *page,
                       RRDENG_READ_ERROR *error);
// A window reader advances over each page and gap starting at the frozen lower bound.
// keep_from is the oldest position its consumer still needs. A page may begin before the new positions.
RRDENG_DEMAND_STATUS rrdeng_reader_window_next(RRDENG_READER *reader, time_t keep_from,
                       const RRDENG_READ_OPERATION *operation, RRDENG_DEMAND_PAGE *page,
                       RRDENG_READ_ERROR *error);
// Select endpoint pins plus exact, transient replay backing before the first window read.
void rrdeng_reader_window_anchor_pins(RRDENG_READER *reader);
void rrdeng_reader_window_roles(RRDENG_READER *reader, bool from, bool to);
bool rrdeng_reader_window_reached(const RRDENG_READER *reader, time_t time);
// The front page belongs to this reader until its next advance, release or close.
const RRDENG_DEMAND_PAGE *rrdeng_reader_front_page(RRDENG_READER *reader);
// Discard positions before first. The bounds only advance. Backing pins follow the reader's policy.
void rrdeng_reader_window_trim(RRDENG_READER *reader, time_t first);
typedef bool (*rrdeng_window_visit_t)(void *context, const STORAGE_POINT *point);
// Visit stored positions in the inclusive interval already acquired. A false visitor result ends the walk.
bool rrdeng_reader_window_visit(RRDENG_READER *reader, time_t first, time_t last,
                       rrdeng_window_visit_t visit, void *context,
                       const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
// Pull replay uses an immutable from snapshot and an active decoder preserved across early termination.
bool rrdeng_reader_window_begin(RRDENG_READER *reader, time_t first, time_t last,
                        const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
RRDENG_DEMAND_STATUS rrdeng_reader_window_read_with_origin(RRDENG_READER *reader, STORAGE_POINT *point,
                        double *origin, const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
static inline RRDENG_DEMAND_STATUS rrdeng_reader_window_read(RRDENG_READER *reader, STORAGE_POINT *point,
                        const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    return rrdeng_reader_window_read_with_origin(reader, point, NULL, operation, error);
}
void rrdeng_reader_window_reset(RRDENG_READER *reader);
void rrdeng_reader_window_suspend(RRDENG_READER *reader);
bool rrdeng_reader_window_extend(RRDENG_READER *reader, time_t last, RRDENG_READ_ERROR *error);
PGD *rrdeng_reader_window_page(RRDENG_READER *reader);
uint32_t rrdeng_reader_window_position(RRDENG_READER *reader);
bool rrdeng_reader_window_last_gap(RRDENG_READER *reader);
bool rrdeng_reader_window_release(RRDENG_READER *reader, time_t first,
                        const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
bool rrdeng_reader_point(RRDENG_READER *reader, uint32_t position, STORAGE_POINT *point,
                       const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
// The two projection readers below report an error only on false. The caller polls at page and row boundaries.
// For bound ordinary tier-0 pages the caller already knows the timestamp.
bool rrdeng_reader_gauge(RRDENG_READER *reader, uint32_t position, NETDATA_DOUBLE *value, RRDENG_READ_ERROR *error);
// The projection consumes the origin only after it accepts a candidate at a tier boundary.
bool rrdeng_reader_point_with_origin(RRDENG_READER *reader, uint32_t position, STORAGE_POINT *point,
                       double *origin, RRDENG_READ_ERROR *error);
bool rrdeng_reader_check_origin(RRDENG_READER *reader, uint32_t position, double origin, bool replay,
                       const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
void rrdeng_reader_close(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation);

#ifdef __cplusplus
}
#endif

#endif
