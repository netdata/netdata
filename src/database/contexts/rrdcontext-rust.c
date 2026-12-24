// SPDX-License-Identifier: GPL-3.0-or-later

// Contexts, instances and metrics, for the crate `netdata-agent`. The contract of each function is in
// src/crates/netdata-agent/src/sys/contexts.rs.

#include "rrdcontext-internal.h"
#include "netdata-agent.h"

// ----------------------------------------------------------------------------
// contexts

RRDCONTEXT_ACQUIRED *nd_agent_context_find(RRDHOST *host, const char *id) {
    return (RRDCONTEXT_ACQUIRED *)dictionary_get_and_acquire_item(host->rrdctx.contexts, id);
}

RRDCONTEXT_ACQUIRED *nd_agent_context_next(RRDHOST *host, RRDCONTEXT_ACQUIRED *after) {
    return (RRDCONTEXT_ACQUIRED *)dictionary_acquired_item_next(host->rrdctx.contexts, (const DICTIONARY_ITEM *)after);
}

const char *nd_agent_context_id(const RRDCONTEXT_ACQUIRED *context) {
    return rrdcontext_acquired_id((RRDCONTEXT_ACQUIRED *)context);
}

bool nd_agent_context_seen_without_data(const RRDCONTEXT_ACQUIRED *context) {
    return rrd_flag_is_deleted(rrdcontext_acquired_value((RRDCONTEXT_ACQUIRED *)context));
}

// ----------------------------------------------------------------------------
// instances

RRDINSTANCE_ACQUIRED *nd_agent_instance_next(RRDCONTEXT_ACQUIRED *context, RRDINSTANCE_ACQUIRED *after) {
    RRDCONTEXT *rc = rrdcontext_acquired_value(context);
    return (RRDINSTANCE_ACQUIRED *)dictionary_acquired_item_next(rc->rrdinstances, (const DICTIONARY_ITEM *)after);
}

const char *nd_agent_instance_id(const RRDINSTANCE_ACQUIRED *instance) {
    return rrdinstance_acquired_id((RRDINSTANCE_ACQUIRED *)instance);
}

bool nd_agent_instance_seen_without_data(const RRDINSTANCE_ACQUIRED *instance) {
    return rrd_flag_is_deleted(rrdinstance_acquired_value((RRDINSTANCE_ACQUIRED *)instance));
}

// call with the metadata lock of the instance held
static nd_agent_instance_info_t rrdinstance_info_dup_unsafe(RRDINSTANCE *ri) {
    return (nd_agent_instance_info_t) {
        .name = string_dup(ri->name),
        .title = string_dup(ri->title),
        .units = string_dup(ri->units),
    };
}

void nd_agent_instance_info(RRDINSTANCE_ACQUIRED *instance, nd_agent_instance_info_t *info) {
    RRDINSTANCE *ri = rrdinstance_acquired_value(instance);

    rrdinstance_metadata_lock(ri);
    *info = rrdinstance_info_dup_unsafe(ri);
    rrdinstance_metadata_unlock(ri);
}

// call with the metadata lock of the instance held; false when they must be loaded first
static bool rrdinstance_labels_unsafe(RRDINSTANCE *ri, RRDLABELS **labels) {
    if(rrdinstance_needs_own_labels(ri))
        return false;

    // the teardown of a chart unlinks it under this lock before it destroys its labels
    RRDSET *st = rrdinstance_rrdset_atomic_load(ri);
    *labels = st ? st->rrdlabels : ri->rrdlabels;
    return true;
}

bool nd_agent_instance_label(RRDINSTANCE_ACQUIRED *instance, const char *name, size_t length, STRING **value) {
    RRDINSTANCE *ri = rrdinstance_acquired_value(instance);
    RRDLABELS *labels;

    rrdinstance_metadata_lock(ri);
    bool loaded = rrdinstance_labels_unsafe(ri, &labels);
    if(loaded)
        *value = rrdlabels_value_dup(labels, name, length);
    rrdinstance_metadata_unlock(ri);

    return loaded;
}

nd_agent_instance_read_t nd_agent_instance_read(RRDINSTANCE_ACQUIRED *instance, nd_agent_instance_info_t *info,
                                                STRING **pairs, size_t capacity, size_t *total) {
    RRDINSTANCE *ri = rrdinstance_acquired_value(instance);
    nd_agent_instance_read_t result = ND_AGENT_INSTANCE_READ_NOT_LOADED;
    RRDLABELS *labels;

    rrdinstance_metadata_lock(ri);
    if(rrdinstance_labels_unsafe(ri, &labels)) {
        *total = rrdlabels_pairs_dup(labels, pairs, capacity);

        result = ND_AGENT_INSTANCE_READ_TOO_SMALL;
        if(*total <= capacity) {
            *info = rrdinstance_info_dup_unsafe(ri);
            result = ND_AGENT_INSTANCE_READ_READ;
        }
    }
    rrdinstance_metadata_unlock(ri);

    return result;
}

bool nd_agent_instance_load_labels(RRDINSTANCE_ACQUIRED *instance, const nd_agent_poll_t *poll) {
    return load_instance_labels_on_demand(rrdinstance_acquired_value(instance), poll->go_on, poll->context);
}

// ----------------------------------------------------------------------------
// metrics

RRDMETRIC_ACQUIRED *nd_agent_metric_next(RRDINSTANCE_ACQUIRED *instance, RRDMETRIC_ACQUIRED *after) {
    RRDINSTANCE *ri = rrdinstance_acquired_value(instance);
    return (RRDMETRIC_ACQUIRED *)dictionary_acquired_item_next(ri->rrdmetrics, (const DICTIONARY_ITEM *)after);
}

const char *nd_agent_metric_id(const RRDMETRIC_ACQUIRED *metric) {
    return rrdmetric_acquired_id((RRDMETRIC_ACQUIRED *)metric);
}

bool nd_agent_metric_seen_without_data(const RRDMETRIC_ACQUIRED *metric) {
    return rrd_flag_is_deleted(rrdmetric_acquired_value((RRDMETRIC_ACQUIRED *)metric));
}

bool nd_agent_metric_is_counter(const RRDMETRIC_ACQUIRED *metric, bool *counter) {
    RRDMETRIC *rm = rrdmetric_acquired_value((RRDMETRIC_ACQUIRED *)metric);
    if(!rrdmetric_uuid_id(rm))
        return false;

    *counter = rrdmetric_algorithm_atomic_load(rm) == RRD_ALGORITHM_INCREMENTAL;
    return true;
}

bool nd_agent_metric_read(RRDMETRIC_ACQUIRED *metric, nd_agent_metric_info_t *info) {
    RRDMETRIC *rm = rrdmetric_acquired_value(metric);
    nd_uuid_t uuid;

    rrdinstance_metadata_lock(rm->ri);
    bool found = rrdmetric_uuid_copy(rm, uuid);
    if(found) {
        memcpy(info->uuid, uuid, sizeof(info->uuid));
        info->name = string_dup(rm->name);
        info->counter = rrdmetric_algorithm_atomic_load(rm) == RRD_ALGORITHM_INCREMENTAL;
    }
    rrdinstance_metadata_unlock(rm->ri);

    return found;
}
