// SPDX-License-Identifier: GPL-3.0-or-later

#include "rrdcontext-internal.h"
#include "rrdcontext-promql.h"

RRD_CONTEXT_LOAD_STATE rrdcontext_promql_host_try_acquire(RRDHOST *host) {
    if(!rw_spinlock_tryread_lock(&host->metadata_lifetime_lock)) return RRD_CONTEXT_LOAD_LOADING;
    RRD_CONTEXT_LOAD_STATE state = __atomic_load_n(&host->rrdctx.initial_load, __ATOMIC_ACQUIRE);
    if(state != RRD_CONTEXT_LOAD_COMPLETE) rrdcontext_promql_host_release(host);
    return state;
}

void rrdcontext_promql_host_release(RRDHOST *host) {
    rw_spinlock_read_unlock(&host->metadata_lifetime_lock);
}

static void *next_item(struct dictionary_foreach *iterator, DICTIONARY *dictionary) {
    void *item;
    if(!iterator->dict) {
        *iterator = (struct dictionary_foreach){.dict = dictionary, .rw = DICTIONARY_LOCK_READ};
        item = dictionary_foreach_start_rw(iterator);
    }
    else item = dictionary_foreach_next(iterator);
    dictionary_foreach_unlock(iterator);
    return item;
}

RRDCONTEXT_PROMQL_ITEM rrdcontext_promql_next(RRDCONTEXT_PROMQL_CURSOR *cursor, RRDHOST *host,
                                              RRDCONTEXT_PROMQL_LEVEL deepest) {
    RRDINSTANCE *instance = cursor->instances.value;
    if(deepest == RRDCONTEXT_PROMQL_METRIC && instance && next_item(&cursor->metrics, instance->rrdmetrics))
        return (RRDCONTEXT_PROMQL_ITEM){.level = RRDCONTEXT_PROMQL_METRIC};
    dictionary_foreach_done(&cursor->metrics);

    RRDCONTEXT *context = cursor->contexts.value;
    if(deepest >= RRDCONTEXT_PROMQL_INSTANCE && context &&
       (instance = next_item(&cursor->instances, context->rrdinstances)))
        return (RRDCONTEXT_PROMQL_ITEM){.level = RRDCONTEXT_PROMQL_INSTANCE, .deleted = rrd_flag_is_deleted(instance)};
    dictionary_foreach_done(&cursor->instances);

    context = next_item(&cursor->contexts, host->rrdctx.contexts);
    if(context)
        return (RRDCONTEXT_PROMQL_ITEM){.level = RRDCONTEXT_PROMQL_CONTEXT,
                                        .context_id = context->id, .deleted = rrd_flag_is_deleted(context)};
    dictionary_foreach_done(&cursor->contexts);
    return (RRDCONTEXT_PROMQL_ITEM){.level = RRDCONTEXT_PROMQL_END};
}

void rrdcontext_promql_close(RRDCONTEXT_PROMQL_CURSOR *cursor) {
    dictionary_foreach_done(&cursor->metrics);
    dictionary_foreach_done(&cursor->instances);
    dictionary_foreach_done(&cursor->contexts);
}

bool rrdcontext_promql_metric_acquire(RRDCONTEXT_PROMQL_CURSOR *cursor, RRDCONTEXT_PROMQL_METRIC_VIEW *view) {
    RRDCONTEXT *context = cursor->contexts.value;
    RRDINSTANCE *instance = cursor->instances.value;
    RRDMETRIC *metric = cursor->metrics.value;
    RRDINSTANCE_ACQUIRED *ria = (RRDINSTANCE_ACQUIRED *)cursor->instances.item;
    RRDSET_ACQUIRED *chart = rrdinstance_rrdset_acquire(ria);
    RRDSET *st = chart ? rrdset_acquired_to_rrdset(chart) : NULL;

    rrdinstance_metadata_lock(instance);
    if(metric->ri != instance || instance->rc != context ||
       rrdinstance_rrdset_atomic_load(instance) != st ||
       (st && st->rrdcontexts.rrdinstance != ria) || !rrdmetric_uuid_copy(metric, view->uuid)) {
        rrdinstance_metadata_unlock(instance);
        rrdset_acquired_release(chart);
        return false;
    }
    // The iterator holds the instance and metric. Only the mutable strings and live chart need references.
    view->generation = instance->metadata_generation;
    view->chart = chart;
    view->context_id = context->id;
    view->chart_id = instance->id;
    view->chart_name = string_dup(instance->name);
    view->units = string_dup(instance->units);
    view->dimension_id = metric->id;
    view->dimension_name = string_dup(metric->name);
    view->incremental = rrdmetric_algorithm_atomic_load(metric) == RRD_ALGORITHM_INCREMENTAL;
    view->chart_labels = st ? st->rrdlabels : instance->rrdlabels;
    view->needs_labels = !st && rrd_flag_check_all(instance, RRD_FLAG_OWN_LABELS | RRD_FLAG_DEMAND_LABELS);
    rrdinstance_metadata_unlock(instance);
    return true;
}

bool rrdcontext_promql_metric_current(RRDCONTEXT_PROMQL_CURSOR *cursor, const RRDCONTEXT_PROMQL_METRIC_VIEW *view) {
    RRDINSTANCE *instance = cursor->instances.value;
    rrdinstance_metadata_lock(instance);
    bool current = instance->metadata_generation == view->generation;
    rrdinstance_metadata_unlock(instance);
    return current;
}

void rrdcontext_promql_metric_release(RRDCONTEXT_PROMQL_METRIC_VIEW *view) {
    string_freez(view->dimension_name);
    string_freez(view->chart_name);
    string_freez(view->units);
    rrdset_acquired_release(view->chart);
}

bool rrdcontext_promql_load_labels(RRDCONTEXT_PROMQL_CURSOR *cursor, bool (*poll)(void *), void *data) {
    return load_instance_labels_on_demand(cursor->instances.value, poll, data);
}

bool rrdcontext_promql_description(RRDCONTEXT_PROMQL_CURSOR *cursor, bool (*poll)(void *), void *data,
                                   RRDCONTEXT_PROMQL_DESCRIPTION *description) {
    RRDINSTANCE *instance = cursor->instances.value;
    *description = (RRDCONTEXT_PROMQL_DESCRIPTION){0};
    struct dictionary_foreach metrics = {0};
    bool complete = true;
    for(RRDMETRIC *metric; (metric = next_item(&metrics, instance->rrdmetrics));) {
        if(!poll(data)) { complete = false; break; }
        if(rrd_flag_is_deleted(metric)) continue;
        if(rrdmetric_algorithm_atomic_load(metric) == RRD_ALGORITHM_INCREMENTAL) description->counter = true;
        else description->gauge = true;
        if(description->gauge && description->counter) break;
    }
    dictionary_foreach_done(&metrics);
    if(complete && (description->counter || description->gauge)) {
        rrdinstance_metadata_lock(instance);
        description->title = string_dup(instance->title);
        description->units = string_dup(instance->units);
        rrdinstance_metadata_unlock(instance);
    }
    return complete;
}
