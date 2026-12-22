// SPDX-License-Identifier: GPL-3.0-or-later

#include "rrdcontext-internal.h"

static __thread size_t th_ignored_metrics = 0, th_ignored_instances = 0, th_zero_retention_metrics = 0;
static __thread size_t th_rowid_lookup_failures = 0;

typedef struct { RRDLABELS *labels; bool (*poll)(void *); void *control; } INSTANCE_LABEL_LOAD;

static bool rrdinstance_load_clabel(SQL_CLABEL_DATA *sld, void *data) {
    INSTANCE_LABEL_LOAD *load = data;
    if(load->poll && !load->poll(load->control)) return false;
    rrdlabels_add(load->labels, sld->label_key, sld->label_value, sld->label_source);
    return true;
}

// Load the own labels of an archived instance from SQLite, when it still needs them. They are read into a private
// set and published in one step, under the instance spinlock, and only if the instance still needs the labels of the
// uuid that was read, so readers of the instance's set never see a partial one. Concurrent callers may each read;
// the first to finish publishes and the others discard theirs.
// The optional poll() runs before every read and for every row: false from it stops the load.
// Returns false when the read failed or was stopped: DEMAND_LABELS stays set, so a later call tries again.
bool load_instance_labels_on_demand(RRDINSTANCE *ri, bool (*poll)(void *), void *control) {
    for(;;) {
        if(poll && !poll(control))
            return false;

        spinlock_lock(&ri->spinlock);
        if(!rrdinstance_needs_own_labels(ri)) {
            spinlock_unlock(&ri->spinlock);
            return true;
        }
        nd_uuid_t uuid;
        bool have_uuid = uuidmap_uuid(ri->uuid, uuid);
        uint32_t generation = ri->labels_generation;
        spinlock_unlock(&ri->spinlock);

        if(!have_uuid)
            return false;

        RRDLABELS *loaded = rrdlabels_create();
        INSTANCE_LABEL_LOAD load = { .labels = loaded, .poll = poll, .control = control };
        if(!ctx_get_label_list(&uuid, rrdinstance_load_clabel, &load)) {
            rrdlabels_destroy(loaded);
            return false;
        }

        spinlock_lock(&ri->spinlock);
        bool publish = rrdinstance_needs_own_labels(ri) && ri->labels_generation == generation;
        if(publish) {
            rrdlabels_replace(ri->rrdlabels, loaded);
            rrd_flag_clear(ri, RRD_FLAG_DEMAND_LABELS);
        }
        spinlock_unlock(&ri->spinlock);

        // the previous contents of the instance's set, or a read that is no longer current
        rrdlabels_destroy(loaded);

        if(publish) {
            rrdinstance_trigger_updates(ri);
            return true;
        }
    }
}

static void rrdinstance_load_dimension_callback(SQL_DIMENSION_DATA *sd, void *data) {
    RRDHOST *host = data;

    UUIDMAP_ID id = uuidmap_create(sd->dim_id);
    time_t min_first_time_t = LONG_MAX, max_last_time_t = 0;
    get_metric_retention_by_id(host, id, &min_first_time_t, &max_last_time_t, NULL);
    if((!min_first_time_t || min_first_time_t == LONG_MAX) && !max_last_time_t) {
        uuidmap_free(id);
        th_zero_retention_metrics++;
        return;
    }

    RRDCONTEXT_ACQUIRED *rca = (RRDCONTEXT_ACQUIRED *)dictionary_get_and_acquire_item(host->rrdctx.contexts, sd->context);
    if(!rca) {
        th_ignored_metrics++;
        uuidmap_free(id);
        return;
    }
    RRDCONTEXT *rc = rrdcontext_acquired_value(rca);
    if(!rc) {
        th_ignored_metrics++;
        dictionary_acquired_item_release(host->rrdctx.contexts, (DICTIONARY_ITEM *)rca);
        uuidmap_free(id);
        return;
    }

    RRDINSTANCE_ACQUIRED *ria = (RRDINSTANCE_ACQUIRED *)dictionary_get_and_acquire_item(rc->rrdinstances, sd->chart_id);
    if(!ria) {
        th_ignored_metrics++;
        rrdcontext_release(rca);
        uuidmap_free(id);
        return;
    }
    RRDINSTANCE *ri = rrdinstance_acquired_value(ria);
    if(!ri) {
        th_ignored_metrics++;
        dictionary_acquired_item_release(rc->rrdinstances, (DICTIONARY_ITEM *)ria);
        rrdcontext_release(rca);
        uuidmap_free(id);
        return;
    }

    // The rows of a chart arrive in dimension rowid (creation) order, chart after chart. When several chart rows
    // merge into this instance (same context and chart id), a metric id can come again from an older dimension
    // row: keep the newer one, as the previous host-wide rowid order did, and carry over only its hidden flag.
    RRDMETRIC_ACQUIRED *rma = (RRDMETRIC_ACQUIRED *)dictionary_get_and_acquire_item(ri->rrdmetrics, sd->id);
    if(unlikely(rma)) {
        RRDMETRIC *rm = rrdmetric_acquired_value(rma);
        UUIDMAP_ID loaded_id = rrdmetric_uuid_id(rm);
        nd_uuid_t loaded_uuid;
        int64_t loaded_rowid = 0;
        bool keep_loaded = false;
        if(loaded_id != id && uuidmap_uuid(loaded_id, loaded_uuid)) {
            int found = ctx_get_dimension_rowid(&loaded_uuid, &loaded_rowid);
            if(found < 0)
                th_rowid_lookup_failures++; // the incoming row wins, as when the rows of a chart come in order
            keep_loaded = found > 0 && loaded_rowid > sd->rowid;
        }
        if(keep_loaded && sd->hidden)
            rrd_flag_set(rm, RRD_FLAG_HIDDEN);
        rrdmetric_release(rma);

        if(keep_loaded) {
            uuidmap_free(id);
            rrdinstance_release(ria);
            rrdcontext_release(rca);
            return;
        }
    }

    RRDMETRIC trm = {
        .uuid = id,
        .id = string_strdupz(sd->id),
        .name = string_strdupz(sd->name),
        .flags = RRD_FLAG_ARCHIVED | RRD_FLAG_UPDATE_REASON_LOAD_SQL, // no need for atomic
        .algorithm = (RRD_ALGORITHM)sd->algorithm,
    };
    if(sd->hidden) trm.flags |= RRD_FLAG_HIDDEN;

    if(!dictionary_set(ri->rrdmetrics, string2str(trm.id), &trm, sizeof(trm))) {
        // the metrics dictionary is being destroyed; the insert callback never
        // ran, so free what we duplicated above (mirrors rrdmetric_free()).
        // NULL is unambiguous here only because value_len > 0 and the name is
        // valid - see the set-family contract in dictionary.h
        th_ignored_metrics++;
        string_freez(trm.id);
        string_freez(trm.name);
        uuidmap_free(trm.uuid);
    }

    rrdinstance_release(ria);
    rrdcontext_release(rca);
}

static void rrdinstance_load_instance_callback(SQL_CHART_DATA *sc, void *data) {
    RRDHOST *host = data;

    RRDCONTEXT tc = {
        .id = string_strdupz(sc->context),
        .title = string_strdupz(sc->title),
        .units = string_strdupz(sc->units),
        .family = string_strdupz(sc->family),
        .priority = sc->priority,
        .chart_type = sc->chart_type,
        .flags = RRD_FLAG_ARCHIVED | RRD_FLAG_UPDATE_REASON_LOAD_SQL, // no need for atomics
        .rrdhost = host,
    };

    RRDCONTEXT_ACQUIRED *rca = (RRDCONTEXT_ACQUIRED *)dictionary_set_and_acquire_item(host->rrdctx.contexts, string2str(tc.id), &tc, sizeof(tc));
    if(!rca) {
        th_ignored_instances++;
        string_freez(tc.id);
        string_freez(tc.title);
        string_freez(tc.units);
        string_freez(tc.family);
        return;
    }

    RRDCONTEXT *rc = rrdcontext_acquired_value(rca);
    if(!rc) {
        th_ignored_instances++;
        rrdcontext_release(rca);
        return;
    }

    RRDINSTANCE tri = {
        .uuid = uuidmap_create(sc->chart_id),
        .id = string_strdupz(sc->id),
        .name = string_strdupz(sc->name),
        .title = string_strdupz(sc->title),
        .units = string_strdupz(sc->units),
        .family = string_strdupz(sc->family),
        .chart_type = sc->chart_type,
        .priority = sc->priority,
        .update_every_s = sc->update_every,
        .flags = RRD_FLAG_ARCHIVED | RRD_FLAG_UPDATE_REASON_LOAD_SQL, // no need for atomics
    };

    RRDINSTANCE_ACQUIRED *ria = (RRDINSTANCE_ACQUIRED *)dictionary_set_and_acquire_item(rc->rrdinstances, sc->id, &tri, sizeof(tri));
    if(!ria) {
        th_ignored_instances++;
        uuidmap_free(tri.uuid);
        string_freez(tri.id);
        string_freez(tri.name);
        string_freez(tri.title);
        string_freez(tri.units);
        string_freez(tri.family);
        rrdcontext_release(rca);
        return;
    }

    rrdinstance_release(ria);
    rrdcontext_release(rca);
}

static void rrdcontext_load_context_callback(VERSIONED_CONTEXT_DATA *ctx_data, void *data) {
    RRDHOST *host = data;
    (void)host;

    // the insert callback replaces the SQLite-owned hub string pointers with
    // owned copies only when hub.version is set - a versionless row would
    // keep dangling pointers, so skip it
    if(unlikely(!ctx_data->version))
        return;

    RRDCONTEXT trc = {
        .id = string_strdupz(ctx_data->id),
        .flags = RRD_FLAG_ARCHIVED | RRD_FLAG_UPDATE_REASON_LOAD_SQL, // no need for atomics

        // no need to set more data here
        // we only need the hub data

        .hub = *ctx_data,
    };
    if(!dictionary_set(host->rrdctx.contexts, string2str(trc.id), &trc, sizeof(trc)))
        // the contexts dictionary is being destroyed; the insert callback never
        // ran, so it never took ownership of the hub strings - only the id we
        // duplicated above is ours to free (mirrors rrdcontext_freez()).
        // NULL is unambiguous here only because value_len > 0 and the name is
        // valid - see the set-family contract in dictionary.h
        string_freez(trc.id);
}

static void rrdhost_load_rrdcontext_data_failed(RRDHOST *host, const char *what) {
    // the SQLite error itself is logged where the statement fails
    nd_log(NDLS_DAEMON, NDLP_ERR,
           "RRDCONTEXT: failed to read the %s of node '%s' from the metadata database; "
           "the Agent will retry the read on restart",
           what, rrdhost_hostname(host));
}

void rrdhost_load_rrdcontext_data(RRDHOST *host, bool update_locked) {
    if(!update_locked) spinlock_lock(&host->rrdhost_update_lock);
    bool created = !host->rrdctx.contexts;
    if(created) {
        __atomic_store_n(&host->rrdctx.initial_load, RRD_CONTEXT_LOAD_LOADING, __ATOMIC_RELEASE);
        rrdhost_create_rrdcontexts(host);
    }
    if(!update_locked) spinlock_unlock(&host->rrdhost_update_lock);
    if(!created) return;
    bool complete = true;
    if (host->rrd_memory_mode != RRD_DB_MODE_DBENGINE)
        goto completed;

    th_ignored_metrics = th_ignored_instances = th_zero_retention_metrics = th_rowid_lookup_failures = 0;

    // a host re-created for the same id must read the writes queued by its previous instance
    ctx_sql_flush(false);

    // A failed read is logged and the load goes on as before: what was read is kept and, as on every load, the
    // instances and contexts left without metrics are deleted. Contexts not read are rebuilt from their charts;
    // charts and dimensions not read are not available until a later load reads them.
    if(!ctx_get_context_list(&host->host_id.uuid, rrdcontext_load_context_callback, host)) {
        complete = false;
        if(!exit_initiated_get())
            rrdhost_load_rrdcontext_data_failed(host, "contexts");
    }
    if (unlikely(exit_initiated_get()))
        goto completed;

    if(!ctx_get_chart_list(&host->host_id.uuid, rrdinstance_load_instance_callback, host)) {
        complete = false;
        if(!exit_initiated_get())
            rrdhost_load_rrdcontext_data_failed(host, "charts");
    }
    if (unlikely(exit_initiated_get()))
        goto completed;

    if(!ctx_get_dimension_list(&host->host_id.uuid, rrdinstance_load_dimension_callback, host)) {
        complete = false;
        if(!exit_initiated_get())
            rrdhost_load_rrdcontext_data_failed(host, "dimensions");
    }
    if(th_rowid_lookup_failures) complete = false;
    if(th_rowid_lookup_failures && !exit_initiated_get())
        nd_log(NDLS_DAEMON, NDLP_ERR,
               "RRDCONTEXT: node '%s': dimension rowid lookup failed %zu times while merging charts; "
               "each failed comparison used the incoming row",
               rrdhost_hostname(host), th_rowid_lookup_failures);
    if (unlikely(exit_initiated_get()))
        goto completed;

    size_t ignored_metrics = th_ignored_metrics, ignored_instances = th_ignored_instances, zero_retention_metrics = th_zero_retention_metrics;
    size_t loaded_metrics = 0, loaded_instances = 0, loaded_contexts = 0;
    size_t loaded_and_deleted_instances = 0, loaded_and_deleted_contexts = 0;

    RRDCONTEXT *rc;
    dfe_start_read(host->rrdctx.contexts, rc) {
        if (unlikely(exit_initiated_get()))
            break;

        size_t instances = 0;

        RRDINSTANCE *ri;
        dfe_start_write(rc->rrdinstances, ri) {
            size_t metrics = 0;

            RRDMETRIC *rm;
            dfe_start_read(ri->rrdmetrics, rm) {
                rrdmetric_trigger_updates(rm);
                loaded_metrics++;
                metrics++;
            }
            dfe_done(rm);
            dictionary_garbage_collect(ri->rrdmetrics);

            if(!metrics) {
                dictionary_del(rc->rrdinstances, ri_dfe.name);
                loaded_and_deleted_instances++;
            }
            else {
                rrdinstance_trigger_updates(ri);
                loaded_instances++;
                instances++;
            }
        }
        dfe_done(ri);
        dictionary_garbage_collect(rc->rrdinstances);

        if(!instances) {
            metadata_queue_ctx_host_cleanup(&host->host_id.uuid, rc_dfe.name);
            rrdcontext_delete_after_loading(host, rc);
            loaded_and_deleted_contexts++;
        }
        else {
            rrdcontext_trigger_updates(rc);
            rrdcontext_initial_processing_after_loading(rc);
            loaded_contexts++;
        }
    }
    dfe_done(rc);
    dictionary_garbage_collect(host->rrdctx.contexts);
    rrdcontext_garbage_collect_single_host(host, false);

    nd_log(NDLS_DAEMON, ignored_metrics || ignored_instances ? NDLP_WARNING : NDLP_NOTICE,
           "RRDCONTEXT: metadata for node '%s': "
           "contexts %zu (deleted %zu), "
           "instances %zu (deleted %zu, ignored %zu), and "
           "metrics %zu (ignored %zu, zero retention %zu)",
           rrdhost_hostname(host),
           loaded_contexts, loaded_and_deleted_contexts,
           loaded_instances, loaded_and_deleted_instances, ignored_instances,
           loaded_metrics, ignored_metrics, zero_retention_metrics);
completed:
    // The dictionary becomes visible earlier; only its creating loader can publish the completed attempt.
    __atomic_store_n(&host->rrdctx.initial_load,
        !complete || exit_initiated_get() ? RRD_CONTEXT_LOAD_UNAVAILABLE : RRD_CONTEXT_LOAD_COMPLETE, __ATOMIC_RELEASE);
}
