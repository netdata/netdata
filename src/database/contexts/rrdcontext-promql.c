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

static RRDCONTEXT *current_context(RRDCONTEXT_PROMQL_CURSOR *cursor) {
    if(!cursor->exact_context) return cursor->contexts.value;
    return cursor->selected.item ? dictionary_acquired_item_value(cursor->selected.item) : NULL;
}

static void finish_context(RRDCONTEXT_PROMQL_CURSOR *cursor) {
    if(!cursor->exact_context) dictionary_foreach_done(&cursor->contexts);
    else if(cursor->selected.item) {
        dictionary_acquired_item_release(cursor->selected.dict, cursor->selected.item);
        cursor->selected.item = NULL;
    }
}

RRDCONTEXT_PROMQL_ITEM rrdcontext_promql_next(RRDCONTEXT_PROMQL_CURSOR *cursor, RRDHOST *host,
                                              RRDCONTEXT_PROMQL_LEVEL deepest) {
    RRDINSTANCE *instance = cursor->instances.value;
    if(deepest == RRDCONTEXT_PROMQL_METRIC && instance && next_item(&cursor->metrics, instance->rrdmetrics))
        return (RRDCONTEXT_PROMQL_ITEM){.level = RRDCONTEXT_PROMQL_METRIC};
    dictionary_foreach_done(&cursor->metrics);

    RRDCONTEXT *context = current_context(cursor);
    if(deepest >= RRDCONTEXT_PROMQL_INSTANCE && context &&
       (instance = next_item(&cursor->instances, context->rrdinstances)))
        return (RRDCONTEXT_PROMQL_ITEM){.level = RRDCONTEXT_PROMQL_INSTANCE, .deleted = rrd_flag_is_deleted(instance)};
    dictionary_foreach_done(&cursor->instances);

    if(!cursor->exact_context)
        context = next_item(&cursor->contexts, host->rrdctx.contexts);
    else if(!context) {
        cursor->selected.dict = host->rrdctx.contexts;
        cursor->selected.item = dictionary_get_and_acquire_item(cursor->selected.dict, cursor->exact_context);
        context = current_context(cursor);
    }
    else context = NULL;
    if(context)
        return (RRDCONTEXT_PROMQL_ITEM){.level = RRDCONTEXT_PROMQL_CONTEXT,
                                        .context_id = context->id, .deleted = rrd_flag_is_deleted(context)};
    finish_context(cursor);
    return (RRDCONTEXT_PROMQL_ITEM){.level = RRDCONTEXT_PROMQL_END};
}

void rrdcontext_promql_close(RRDCONTEXT_PROMQL_CURSOR *cursor) {
    dictionary_foreach_done(&cursor->metrics);
    dictionary_foreach_done(&cursor->instances);
    finish_context(cursor);
}

bool rrdcontext_promql_metric_lock(RRDCONTEXT_PROMQL_CURSOR *cursor, RRDCONTEXT_PROMQL_METRIC_VIEW *view) {
    RRDCONTEXT *context = current_context(cursor);
    RRDINSTANCE *instance = cursor->instances.value;
    RRDMETRIC *metric = cursor->metrics.value;
    rrdinstance_metadata_lock(instance);
    if(metric->ri != instance || instance->rc != context || !rrdmetric_uuid_copy(metric, view->uuid)) {
        rrdinstance_metadata_unlock(instance);
        return false;
    }
    view->context_id = context->id;
    view->chart_id = instance->id;
    view->chart_name = instance->name;
    view->units = instance->units;
    view->dimension_id = metric->id;
    view->dimension_name = metric->name;
    view->incremental = rrdmetric_algorithm_atomic_load(metric) == RRD_ALGORITHM_INCREMENTAL;
    // Teardown unlinks the chart under this lock before destroying its labels.
    RRDSET *st = rrdinstance_rrdset_atomic_load(instance);
    view->chart_labels = st ? st->rrdlabels : instance->rrdlabels;
    view->needs_labels = !st && rrd_flag_check_all(instance, RRD_FLAG_OWN_LABELS | RRD_FLAG_DEMAND_LABELS);
    return true;
}

void rrdcontext_promql_metric_unlock(RRDCONTEXT_PROMQL_CURSOR *cursor) {
    rrdinstance_metadata_unlock(cursor->instances.value);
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
