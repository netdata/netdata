// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PERFLIB_RRD_H
#define NETDATA_PERFLIB_RRD_H

#include "database/rrd.h"

typedef struct perflib_worker_state {
    bool initialized;
    bool seen;
    size_t counter_count;
    max_align_t data[];
} PERFLIB_WORKER_STATE;

bool perflib_counter_type_is_incremental(uint32_t counter_type);
bool perflib_counter_type_is_32bit(uint32_t counter_type);
bool perflib_counter_type_is_32bit_rate(uint32_t counter_type);
uint64_t perflib_counter_delta(uint64_t previous, uint64_t current, bool is_32bit);
bool perflib_average_timer_ms(const COUNTER_DATA *d, double *ms);
bool perflib_average_bulk(const COUNTER_DATA *d, double *value);
bool perflib_average_bulk_integer(const COUNTER_DATA *d, uint64_t *value);
enum perflib_aggregate_mode {
    PERFLIB_AGGREGATE_SUM,
    PERFLIB_AGGREGATE_INCREMENTAL,
    PERFLIB_AGGREGATE_MAXIMUM,
};
void perflib_aggregate_instance_sample(
    COUNTER_DATA *aggregate,
    const COUNTER_DATA *sample,
    bool *has_previous,
    enum perflib_aggregate_mode mode);
DICTIONARY *perflib_worker_dictionary_create(size_t counter_count);
PERFLIB_WORKER_STATE *perflib_worker_state_get(DICTIONARY *workers, const char *key, size_t counter_count);
bool *perflib_worker_state_has_sample(PERFLIB_WORKER_STATE *worker);
COUNTER_DATA *perflib_worker_state_counters(PERFLIB_WORKER_STATE *worker);

// Stale-instance sweeps over a dictionary of per-instance state; the dictionary's delete callback obsoletes the charts.
// Deletes every item whose usec_t at last_collected_offset is not now_ut (every item when all is true).
void perflib_dictionary_remove_stale(DICTIONARY *dict, size_t last_collected_offset, usec_t now_ut, bool all);
// Clear, then later sweep, the bool at seen_offset of every item.
void perflib_dictionary_mark_unseen(DICTIONARY *dict, size_t seen_offset);
void perflib_dictionary_remove_unseen(DICTIONARY *dict, size_t seen_offset);

RRDDIM *perflib_rrddim_add(
    RRDSET *st,
    const char *id,
    const char *name,
    collected_number multiplier,
    collected_number divider,
    COUNTER_DATA *cd);
collected_number perflib_rrddim_set_by_pointer(RRDSET *st, RRDDIM *rd, COUNTER_DATA *cd);

#endif //NETDATA_PERFLIB_RRD_H
