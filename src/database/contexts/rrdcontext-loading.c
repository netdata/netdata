// SPDX-License-Identifier: GPL-3.0-or-later

#include "rrdcontext-internal.h"

static __thread size_t th_ignored_metrics = 0, th_ignored_instances = 0, th_zero_retention_metrics = 0;

// Instances that more than one chart row merges into (same context and type.id, different chart UUIDs).
// Dimension rows arrive chart by chart, so for these instances they are held back and replayed in dimension
// rowid order once the read ends: the first row of a metric keeps its position in the instance and the last one
// its UUID, name and algorithm, as when the dimensions of the whole host were read in rowid order.
static __thread Pvoid_t th_merged_instances = NULL; // RRDINSTANCE * -> 1

typedef struct {
    int64_t rowid;
    UUIDMAP_ID uuid;
    STRING *id;
    STRING *name;
    bool hidden;
    RRD_ALGORITHM algorithm;
    RRDCONTEXT_ACQUIRED *rca;
    RRDINSTANCE_ACQUIRED *ria;
} DEFERRED_DIMENSION;

static __thread struct {
    DEFERRED_DIMENSION *array;
    size_t used;
    size_t size;
} th_deferred = { 0 };

static void rrdinstance_load_clabel(SQL_CLABEL_DATA *sld, void *data) {
    RRDINSTANCE *ri = data;
    rrdlabels_add(ri->rrdlabels, sld->label_key, sld->label_value, sld->label_source);
}

void load_instance_labels_on_demand(nd_uuid_t *uuid, void *data) {
    ctx_get_label_list(uuid, rrdinstance_load_clabel, data);
}

// takes ownership of uuid, id and name
static void rrdinstance_load_metric(RRDINSTANCE *ri, UUIDMAP_ID uuid, STRING *id, STRING *name, bool hidden, RRD_ALGORITHM algorithm) {
    RRDMETRIC trm = {
        .uuid = uuid,
        .id = id,
        .name = name,
        .flags = RRD_FLAG_ARCHIVED | RRD_FLAG_UPDATE_REASON_LOAD_SQL, // no need for atomic
        .algorithm = algorithm,
    };
    if(hidden) trm.flags |= RRD_FLAG_HIDDEN;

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

    if(unlikely(th_merged_instances && JudyLGet(th_merged_instances, (Word_t)ri, PJE0))) {
        // keep the references until the replay
        if(th_deferred.used == th_deferred.size) {
            th_deferred.size = th_deferred.size ? th_deferred.size * 2 : 1024;
            th_deferred.array = reallocz(th_deferred.array, th_deferred.size * sizeof(*th_deferred.array));
        }
        th_deferred.array[th_deferred.used++] = (DEFERRED_DIMENSION) {
            .rowid = sd->rowid,
            .uuid = id,
            .id = string_strdupz(sd->id),
            .name = string_strdupz(sd->name),
            .hidden = sd->hidden,
            .algorithm = (RRD_ALGORITHM)sd->algorithm,
            .rca = rca,
            .ria = ria,
        };
        return;
    }

    rrdinstance_load_metric(ri, id, string_strdupz(sd->id), string_strdupz(sd->name), sd->hidden, (RRD_ALGORITHM)sd->algorithm);

    rrdinstance_release(ria);
    rrdcontext_release(rca);
}

static int deferred_dimension_compar(const void *a, const void *b) {
    int64_t ra = ((const DEFERRED_DIMENSION *)a)->rowid;
    int64_t rb = ((const DEFERRED_DIMENSION *)b)->rowid;
    return (ra > rb) - (ra < rb);
}

// load the held back dimensions in rowid order (apply), or drop them (on exit), and forget the merged instances
static void rrdinstance_load_deferred_dimensions(bool apply) {
    if(apply && th_deferred.used > 1)
        qsort(th_deferred.array, th_deferred.used, sizeof(*th_deferred.array), deferred_dimension_compar);

    for(size_t i = 0; i < th_deferred.used; i++) {
        DEFERRED_DIMENSION *dd = &th_deferred.array[i];

        if(apply)
            rrdinstance_load_metric(rrdinstance_acquired_value(dd->ria), dd->uuid, dd->id, dd->name, dd->hidden, dd->algorithm);
        else {
            string_freez(dd->id);
            string_freez(dd->name);
            uuidmap_free(dd->uuid);
        }

        rrdinstance_release(dd->ria);
        rrdcontext_release(dd->rca);
    }

    freez(th_deferred.array);
    memset(&th_deferred, 0, sizeof(th_deferred));
    JudyLFreeArray(&th_merged_instances, PJE0);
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

    // only this thread adds instances while the host loads, so this tells if another chart row created it
    bool merged = dictionary_get(rc->rrdinstances, sc->id) != NULL;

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

    if(unlikely(merged)) {
        Pvoid_t *PValue = JudyLIns(&th_merged_instances, (Word_t)rrdinstance_acquired_value(ria), PJE0);
        *PValue = (void *)1;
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
    nd_log(NDLS_DAEMON, NDLP_ERR,
           "RRDCONTEXT: failed to read the %s of node '%s' from the metadata database; "
           "archived charts that were not read are not available until the next restart",
           what, rrdhost_hostname(host));
}

void rrdhost_load_rrdcontext_data(RRDHOST *host) {
    if(host->rrdctx.contexts) return;

    rrdhost_create_rrdcontexts(host);
    if (host->rrd_memory_mode != RRD_DB_MODE_DBENGINE)
        return;

    th_ignored_metrics = th_ignored_instances = th_zero_retention_metrics = 0;

    // a host re-created for the same id must read the writes queued by its previous instance
    ctx_sql_flush(false);

    // A failed read is logged and the load goes on, as before: whatever was read is kept and, as on every load,
    // the instances and contexts left without metrics are deleted. The ones that were not read are not available
    // until a later load reads them.
    if(!ctx_get_context_list(&host->host_id.uuid, rrdcontext_load_context_callback, host) && !exit_initiated_get())
        rrdhost_load_rrdcontext_data_failed(host, "contexts");
    if (unlikely(exit_initiated_get()))
        return;

    if(!ctx_get_chart_list(&host->host_id.uuid, rrdinstance_load_instance_callback, host) && !exit_initiated_get())
        rrdhost_load_rrdcontext_data_failed(host, "charts");
    if (unlikely(exit_initiated_get())) {
        rrdinstance_load_deferred_dimensions(false);
        return;
    }

    if(!ctx_get_dimension_list(&host->host_id.uuid, rrdinstance_load_dimension_callback, host) && !exit_initiated_get())
        rrdhost_load_rrdcontext_data_failed(host, "dimensions");
    if (unlikely(exit_initiated_get())) {
        rrdinstance_load_deferred_dimensions(false);
        return;
    }
    rrdinstance_load_deferred_dimensions(true);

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
                rrdmetric_trigger_updates(rm, __FUNCTION__ );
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
                rrdinstance_trigger_updates(ri, __FUNCTION__);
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
            rrdcontext_trigger_updates(rc, __FUNCTION__);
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
}
