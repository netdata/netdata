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
    // Optional borrowed dictionary key, fixed for the lifetime of the cursor.
    const char *exact_context;
    union {
        struct dictionary_foreach contexts;
        struct {
            DICTIONARY *dict;
            const DICTIONARY_ITEM *item;
        } selected;
    };
    struct dictionary_foreach instances, metrics;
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
    nd_uuid_t uuid;
    STRING *context_id, *chart_id, *chart_name, *units, *dimension_id, *dimension_name;
    RRDLABELS *chart_labels;
    bool incremental, needs_labels;
} RRDCONTEXT_PROMQL_METRIC_VIEW;

// Successful lock binds the UUID and all mutable fields to one instance. Retain strings before unlock.
// It fails for a metric without a UUID: its chart changed context, and the metric of the new context has the samples.
bool rrdcontext_promql_metric_lock(RRDCONTEXT_PROMQL_CURSOR *cursor, RRDCONTEXT_PROMQL_METRIC_VIEW *view);
void rrdcontext_promql_metric_unlock(RRDCONTEXT_PROMQL_CURSOR *cursor);
// Call unlocked, then lock and check the metric again.
bool rrdcontext_promql_load_labels(RRDCONTEXT_PROMQL_CURSOR *cursor, bool (*poll)(void *), void *data);

typedef struct {
    STRING *title, *units;
    bool gauge, counter;
} RRDCONTEXT_PROMQL_DESCRIPTION;

// Descriptions use non-deleted metrics regardless of storage retention. The caller releases both strings.
bool rrdcontext_promql_description(RRDCONTEXT_PROMQL_CURSOR *cursor, bool (*poll)(void *), void *data,
                                   RRDCONTEXT_PROMQL_DESCRIPTION *description);

#endif
