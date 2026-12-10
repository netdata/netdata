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

// Table-driven charts: one perflib_chart row per chart, in a static (mutable) array, because each row keeps its
// RRDSET, and each dimension its RRDDIM and COUNTER_DATA, across collections.
#define PERFLIB_CHART_MAX_DIMS 8

struct perflib_chart_dim {
    COUNTER_DATA cd; // .cd.key = the counter to read; no key = the value comes from the chart's value hook
    const char *id;
    collected_number multiplier;
    collected_number divisor;
    RRD_ALGORITHM algorithm;
    RRDDIM *rd;
};

struct perflib_chart;

// Fills values[] (one per dimension, in order) after the keyed dimensions were read; false skips the chart.
typedef bool (*perflib_chart_value_cb)(
    struct perflib_chart *chart,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    collected_number *values);

typedef bool (*perflib_counter_read_cb)(PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType, COUNTER_DATA *cd);

struct perflib_chart {
    const char *id;
    const char *family;
    const char *context;
    const char *title;
    const char *units;
    long priority;
    RRDSET_TYPE chart_type;
    perflib_chart_value_cb values; // NULL: every dimension charts its counter's raw current.Data
    struct perflib_chart_dim *dims;
    size_t dim_count;
    RRDSET *st;
};

// One dimension row: the counter key (NULL when the chart's value hook supplies the value), then the rrddim_add()
// arguments.
#define PERFLIB_DIM(counter_key, dim_id, dim_multiplier, dim_divisor, dim_algorithm)                                  \
    {.cd = {.key = (counter_key)},                                                                                     \
     .id = (dim_id),                                                                                                   \
     .multiplier = (dim_multiplier),                                                                                   \
     .divisor = (dim_divisor),                                                                                         \
     .algorithm = (dim_algorithm)}

// The dimension rows of a perflib_chart initializer: sets .dims and .dim_count.
#define PERFLIB_DIMS(...)                                                                                              \
    .dims = (struct perflib_chart_dim[]){__VA_ARGS__},                                                                 \
    .dim_count = sizeof((struct perflib_chart_dim[]){__VA_ARGS__}) / sizeof(struct perflib_chart_dim)

// Updates the charts in order. A chart is updated only when all its keyed counters were read (all are probed, so
// each recovers on its own) and its value hook, if any, succeeded; otherwise nothing is published for it this
// collection. Charts and dimensions are created on their first update.
void perflib_charts_collect(
    struct perflib_chart *charts,
    size_t count,
    const char *type,
    const char *module,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    perflib_counter_read_cb read,
    int update_every);

#endif //NETDATA_PERFLIB_RRD_H
