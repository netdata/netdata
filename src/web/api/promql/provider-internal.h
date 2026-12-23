// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_PROVIDER_INTERNAL_H
#define NETDATA_PROMQL_PROVIDER_INTERNAL_H

#include "provider.h"
#include "database/contexts/rrdcontext-promql.h"
#include "database/engine/demand.h"
#include "database/engine/rrdengineapi.h"

_Static_assert(RRD_STORAGE_TIERS == NETDATA_PROMQL_MAX_TIERS, "the engine reports every storage tier");

static inline void promql_provider_count(PROMQL_PROVIDER *provider, uint64_t *counter, uint64_t amount) {
    if(amount > UINT64_MAX - *counter) {
        *counter = UINT64_MAX;
        provider->usage.overflowed = true;
    }
    else *counter += amount;
}

typedef struct promql_label_set PROMQL_LABEL_SET;

typedef struct promql_host {
    struct promql_host *next;
    RRDHOST *host;
    size_t references;
    uint32_t tier_count;
    PROMQL_LABEL_SET *labels;
} PROMQL_HOST;

typedef struct promql_physical {
    PROMQL_PROVIDER *provider;
    PROMQL_HOST *host;
    nd_uuid_t uuid;
    size_t references;
    PROMQL_LABEL_SET *chart_labels, *host_labels;
    STRING *dimension_id, *dimension_name;
    bool incremental, basis_selected, anchored;
    METRIC *metrics[RRD_STORAGE_TIERS];
    RRDENG_READ_TIER_SPAN spans[RRDENG_READ_MAX_SPANS];
    uint32_t span_count;
    RRDENG_READ_PROMISE promises[];
} PROMQL_PHYSICAL;

static inline int64_t promql_ceil_seconds(int64_t milliseconds) {
    return milliseconds / 1000 + (milliseconds % 1000 > 0);
}

static inline int64_t promql_floor_seconds(int64_t milliseconds) {
    return milliseconds / 1000 - (milliseconds % 1000 < 0);
}

static inline bool promql_storage_interval(netdata_promql_bounds_t bounds, time_t *first, time_t *last) {
    int64_t begin = MAX(promql_ceil_seconds(bounds.start_ms), INT64_C(1));
    int64_t end = MIN(promql_floor_seconds(bounds.end_ms), (int64_t)nd_time_t_max());
    if(bounds.start_ms > bounds.end_ms || begin > end) return false;
    *first = (time_t)begin;
    *last = (time_t)end;
    return true;
}

typedef struct {
    PROMQL_PROVIDER *provider;
    struct dictionary_foreach hosts;
    RRDCONTEXT_PROMQL_CURSOR catalogue;
    PROMQL_LABEL_SET *chart_labels;
    bool hosts_started, scoped_done;
    bool context_represented, names_only;
    bool context_selected, instance_selected;
    PROMQL_HOST *host;
    PROMQL_PHYSICAL *pending_alias;
    netdata_promql_matcher_t *prefilters;
    size_t prefilter_count;
} PROMQL_SELECTION;

typedef struct {
    PROMQL_PHYSICAL *physical;
    size_t label_count;
    netdata_promql_label_t labels[];
} PROMQL_SERIES;

int promql_label_compare(netdata_promql_bytes_t a, netdata_promql_bytes_t b);
PROMQL_HOST *promql_host_acquire(PROMQL_PROVIDER *provider, RRDHOST *host, bool *busy);
void promql_host_release(PROMQL_PROVIDER *provider, PROMQL_HOST *host);
void promql_physical_release(PROMQL_PHYSICAL *physical);
netdata_promql_status_t promql_metadata_next(PROMQL_SELECTION *selection, netdata_promql_series_t *out);
netdata_promql_status_t promql_metadata_describe(void *context, netdata_promql_bytes_t metric,
                                                 netdata_promql_describe_t describe, void *data);
void promql_selection_destroy(PROMQL_SELECTION *selection);
void promql_selection_prefilters(PROMQL_SELECTION *selection, const netdata_promql_matcher_t *matchers, size_t count);
// Both keep the reason for the reader's `failure`.
netdata_promql_status_t promql_provider_error(PROMQL_PROVIDER *provider, const char *message);
netdata_promql_status_t promql_storage_error(PROMQL_PROVIDER *provider, RRDENG_READ_ERROR failure);

#endif
