// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_RRDCONTEXT_PROMQL_H
#define NETDATA_RRDCONTEXT_PROMQL_H

#include "rrdcontext.h"

// Only COMPLETE transfers a host lifetime guard. The caller holds the host registry read lock.
RRD_CONTEXT_LOAD_STATE rrdcontext_promql_host_try_acquire(RRDHOST *host);
void rrdcontext_promql_host_release(RRDHOST *host);

typedef enum {
    RRDCONTEXT_PROMQL_END,
    RRDCONTEXT_PROMQL_CONTEXT,
    RRDCONTEXT_PROMQL_INSTANCE,
    RRDCONTEXT_PROMQL_METRIC,
} RRDCONTEXT_PROMQL_LEVEL;

typedef struct {
    struct dictionary_foreach contexts, instances, metrics;
} RRDCONTEXT_PROMQL_CURSOR;

typedef struct {
    RRDCONTEXT_PROMQL_LEVEL level;
    STRING *context_id;
    bool deleted;
} RRDCONTEXT_PROMQL_ITEM;

// Start with a zeroed cursor. deepest limits the next descent, so excluded subtrees cost no child visits.
// The current items are retained without a dictionary lock until the next advance or close.
RRDCONTEXT_PROMQL_ITEM rrdcontext_promql_next(RRDCONTEXT_PROMQL_CURSOR *cursor, RRDHOST *host,
                                              RRDCONTEXT_PROMQL_LEVEL deepest);
void rrdcontext_promql_close(RRDCONTEXT_PROMQL_CURSOR *cursor);

typedef struct {
    uint64_t generation;
    RRDSET_ACQUIRED *chart;
    nd_uuid_t uuid;
    STRING *context_id, *chart_id, *chart_name, *units, *dimension_id, *dimension_name;
    RRDLABELS *chart_labels;
    bool incremental, needs_labels;
} RRDCONTEXT_PROMQL_METRIC_VIEW;

// The view owns its chart and mutable strings until released. The iterator pins the metric and instance.
bool rrdcontext_promql_metric_acquire(RRDCONTEXT_PROMQL_CURSOR *cursor, RRDCONTEXT_PROMQL_METRIC_VIEW *view);
bool rrdcontext_promql_metric_current(RRDCONTEXT_PROMQL_CURSOR *cursor, const RRDCONTEXT_PROMQL_METRIC_VIEW *view);
void rrdcontext_promql_metric_release(RRDCONTEXT_PROMQL_METRIC_VIEW *view);
// Release the view before loading, then acquire the updated metric.
bool rrdcontext_promql_load_labels(RRDCONTEXT_PROMQL_CURSOR *cursor, bool (*poll)(void *), void *data);

typedef struct {
    STRING *title, *units;
    bool gauge, counter;
} RRDCONTEXT_PROMQL_DESCRIPTION;

// Descriptions use non-deleted metrics regardless of storage retention. The caller releases both strings.
bool rrdcontext_promql_description(RRDCONTEXT_PROMQL_CURSOR *cursor, bool (*poll)(void *), void *data,
                                   RRDCONTEXT_PROMQL_DESCRIPTION *description);

#endif
