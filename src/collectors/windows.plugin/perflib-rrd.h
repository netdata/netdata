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

// Table-driven charts: one perflib_chart row per chart. Object scope (perflib_charts_collect): the table is static
// and mutable, because each row keeps its RRDSET, and each dimension its RRDDIM and COUNTER_DATA, across collections.
// Per instance (perflib_instance_charts_collect): the table is static const, a pure definition; that state lives in
// each instance's struct perflib_instance_charts.
#define PERFLIB_CHART_MAX_DIMS 16

struct perflib_chart_dim {
    COUNTER_DATA cd; // .cd.key = the counter to read; no key = the value comes from the chart's value hook
    const char *id;
    const char *name;
    collected_number multiplier;
    collected_number divisor;
    RRD_ALGORITHM algorithm;
    bool typed; // created by perflib_rrddim_add() and set by perflib_rrddim_set_by_pointer(): the counter type picks
                // the algorithm and scaling (.algorithm and value hooks do not apply); needs a .cd.key
    RRDDIM *rd;
};

struct perflib_chart;
struct perflib_instance;

// Fills values[] (one per dimension, in order) after the keyed dimensions were read; false skips the chart. Runs
// only when every keyed counter of the chart was read: a hook sets all its dimensions or none.
typedef bool (*perflib_chart_value_cb)(
    struct perflib_chart *chart,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    collected_number *values);

// The same for per-instance tables: counters[] are this instance's counters of the chart, one per dimension.
typedef bool (*perflib_instance_value_cb)(
    const struct perflib_chart *chart,
    const struct perflib_instance *inst,
    COUNTER_DATA *counters,
    collected_number *values);

typedef bool (*perflib_counter_read_cb)(PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType, COUNTER_DATA *cd);

struct perflib_chart {
    const char *type; // NULL: the collect call's type (object scope) or the set's type (per instance)
    const char *id;   // per instance: appended to the instance id with '_'; NULL: the instance id alone
    const char *family;
    const char *context;
    const char *title;
    const char *units;
    long priority;
    RRDSET_TYPE chart_type;
    perflib_chart_value_cb values;                   // object scope; NULL: every dimension charts current.Data
    perflib_instance_value_cb instance_values;       // per instance; NULL: every dimension charts current.Data
    struct perflib_chart_dim *dims;
    size_t dim_count;
    RRDSET *st; // object scope only
};

// One dimension row: the counter key (NULL when the chart's value hook supplies the value), then the rrddim_add()
// arguments.
#define PERFLIB_DIM(counter_key, dim_id, dim_multiplier, dim_divisor, dim_algorithm)                                  \
    PERFLIB_DIM_NAMED(counter_key, dim_id, NULL, dim_multiplier, dim_divisor, dim_algorithm)

#define PERFLIB_DIM_NAMED(counter_key, dim_id, dim_name, dim_multiplier, dim_divisor, dim_algorithm)                  \
    {.cd = {.key = (counter_key)},                                                                                     \
     .id = (dim_id),                                                                                                   \
     .name = (dim_name),                                                                                               \
     .multiplier = (dim_multiplier),                                                                                   \
     .divisor = (dim_divisor),                                                                                         \
     .algorithm = (dim_algorithm)}

// A typed dimension row (see .typed): the counter type picks the algorithm.
#define PERFLIB_DIM_TYPED(counter_key, dim_id, dim_name, dim_multiplier, dim_divisor)                                 \
    {.cd = {.key = (counter_key)},                                                                                     \
     .id = (dim_id),                                                                                                   \
     .name = (dim_name),                                                                                               \
     .multiplier = (dim_multiplier),                                                                                   \
     .divisor = (dim_divisor),                                                                                         \
     .typed = true}

// The dimension rows of a perflib_chart initializer: sets .dims and .dim_count.
#define PERFLIB_DIMS(...)                                                                                              \
    .dims = (struct perflib_chart_dim[]){__VA_ARGS__},                                                                 \
    .dim_count = sizeof((struct perflib_chart_dim[]){__VA_ARGS__}) / sizeof(struct perflib_chart_dim)

// Updates the charts in order. Every keyed counter is read (so each recovers on its own). Without a value hook, the
// dimensions whose counter was read are set and the rest stay unset, so rrdset_done() stores a gap for them only;
// the chart is skipped when none was read. An incremental dimension whose counter is back after a failed read
// restarts its rate: its first value back is a new baseline, so the delta it missed is not charted as one point.
// With a value hook, the chart is updated only when all its keyed counters were read and the hook succeeded;
// otherwise nothing is published for it this collection. Charts and all their dimensions are created on their first
// update, which waits until every typed dimension's counter was read (its counter type picks the algorithm).
void perflib_charts_collect(
    struct perflib_chart *charts,
    size_t count,
    const char *type,
    const char *module,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    perflib_counter_read_cb read,
    int update_every);

// Per-instance charts.

// What one collect call is about: the default read uses pDataBlock, pObjectType and pi; data is the caller's
// per-instance pointer (usually its dictionary value) for its read and value hooks. pi MAY be NULL when the set has
// its own read.
struct perflib_instance {
    PERF_DATA_BLOCK *pDataBlock;
    PERF_OBJECT_TYPE *pObjectType;
    PERF_INSTANCE_DEFINITION *pi;
    void *data;
};

// Reads the keyed counter cd->key of the instance into cd; false: not available this collection.
typedef bool (*perflib_instance_read_cb)(const struct perflib_instance *inst, COUNTER_DATA *cd);

struct perflib_instance_chart_set;

// Writes the chart id of one row of one instance into id (size bytes).
typedef void (*perflib_instance_chart_id_cb)(
    const struct perflib_instance_chart_set *set,
    const struct perflib_chart *chart,
    const char *instance_id,
    char *id,
    size_t size);

// One per table, constant.
struct perflib_instance_chart_set {
    const struct perflib_chart *charts;
    size_t count;
    const char *type;              // chart type of rows without one
    const char *module;
    const char *id_prefix;         // chart id = id_prefix + instance id [+ '_' + row id]; NULL: none
    const char *label_key;         // one label, key = label_key, value = label_value (then required); NULL: none
    perflib_instance_read_cb read; // NULL: perflibGetInstanceCounter() on inst->pi
    perflib_instance_chart_id_cb chart_id; // NULL: id_prefix + instance id [+ '_' + row id]
};

#define PERFLIB_INSTANCE_CHART_SET(table, ...) {.charts = (table), .count = _countof(table), __VA_ARGS__}

// One instance's chart state, bound to one set on first use; all zero (as dictionary values start) = nothing
// allocated or created yet. Owned by the helper: callers only embed it.
struct perflib_instance_charts {
    const struct perflib_instance_chart_set *set;
    RRDSET **st;       // one per chart
    RRDDIM **rd;       // one per dimension, the rows' dimensions in table order
    COUNTER_DATA *cd;  // same layout; each starts as a copy of its row's .cd (key and flags)
};

// Updates every chart of one instance, in table order, with the rule of perflib_charts_collect(): each row through
// perflib_instance_chart_update() with the id from set->chart_id, or else id_prefix + instance_id [+ '_' + row id] as
// formatted by snprintfz(id, RRD_ID_LENGTH_MAX, ...) (instance_id sanitized by the caller if needed), then
// rrdset_done().
void perflib_instance_charts_collect(
    const struct perflib_instance_chart_set *set,
    struct perflib_instance_charts *state,
    const char *instance_id,
    const char *label_value,
    const struct perflib_instance *inst,
    int update_every);

// One row of one instance, for files that build their own chart ids or need work before the sample completes
// (id is used only when the chart is created):
// reads the row's keyed counters, runs its value hook, creates the chart (with id and the set's label) on first use
// and writes the dimensions, by the rule of perflib_charts_collect() (some dimensions MAY be left unset). Returns the
// chart with the sample NOT completed: the caller adds what it needs (more labels when *created, chart variables,
// baseline adjustments) and calls rrdset_done(). NULL: nothing written this collection: no keyed counter was read,
// the row's value hook could not run or failed, the chart is not created yet because a typed counter was not read,
// or the call is invalid (chart_index out of range, no pi and no set read, more than PERFLIB_CHART_MAX_DIMS
// dimensions, state bound to another set).
RRDSET *perflib_instance_chart_update(
    const struct perflib_instance_chart_set *set,
    struct perflib_instance_charts *state,
    size_t chart_index,
    const char *id,
    const char *label_value,
    const struct perflib_instance *inst,
    int update_every,
    bool *created);

// Marks the instance's charts obsolete and frees its state (all zero again); from a dictionary delete callback or an
// explicit cleanup. The state MUST be the only owner of its charts' type.id: two instances whose ids collide share
// one RRDSET, and releasing either would obsolete the chart the other still writes to.
void perflib_instance_charts_release(struct perflib_instance_charts *state);

#endif //NETDATA_PERFLIB_RRD_H
