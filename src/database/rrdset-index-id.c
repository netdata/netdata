// SPDX-License-Identifier: GPL-3.0-or-later

#include "rrdset-index-id.h"
#include "rrdset-index-name.h"
#include "rrdset-slots.h"

// --------------------------------------------------------------------------------------------------------------------
// tier1/2 spread over time

static size_t global_rrdset_counter = 0;
static uint16_t rrdset_collection_modulo_init(void) {
    return __atomic_fetch_add(&global_rrdset_counter, 1, __ATOMIC_RELAXED) % 65535;
}

uint16_t rrddim_collection_modulo(RRDSET *st, uint32_t spread) {
    if(!spread) spread = 65535;
    spread = MIN(spread, 65535);
    return 1 + (st->collection_modulo % spread);
}

// --------------------------------------------------------------------------------------------------------------------

static inline void rrdset_update_permanent_labels(RRDSET *st) {
    if(!st->rrdlabels) return;

    rrdlabels_add(st->rrdlabels, "_collect_plugin", rrdset_plugin_name(st), RRDLABEL_SRC_AUTO | RRDLABEL_FLAG_DONT_DELETE);
    rrdlabels_add(st->rrdlabels, "_collect_module", rrdset_module_name(st), RRDLABEL_SRC_AUTO | RRDLABEL_FLAG_DONT_DELETE);
}

// --------------------------------------------------------------------------------------------------------------------
// RRDSET index

struct rrdset_constructor {
    RRDHOST *host;
    const char *type;
    const char *id;
    const char *name;
    const char *family;
    const char *context;
    const char *title;
    const char *units;
    const char *plugin;
    const char *module;
    long priority;
    int update_every;
    RRDSET_TYPE chart_type;
    RRD_DB_MODE memory_mode;
    long history_entries;

    enum {
        RRDSET_REACT_NONE                   = 0,
        RRDSET_REACT_NEW                    = (1 << 0),
        RRDSET_REACT_UPDATED                = (1 << 1),
        RRDSET_REACT_PLUGIN_UPDATED         = (1 << 2),
        RRDSET_REACT_MODULE_UPDATED         = (1 << 3),
        RRDSET_REACT_CHART_ACTIVATED        = (1 << 4),
    } react_action;
};

// the constructor - the dictionary is write locked while this runs
static void rrdset_insert_callback(const DICTIONARY_ITEM *item __maybe_unused, void *rrdset, void *constructor_data) {
    struct rrdset_constructor *ctr = constructor_data;
    RRDHOST *host = ctr->host;
    RRDSET *st = rrdset;

    spinlock_init(&st->destroy_lock);

    const char *chart_full_id = dictionary_acquired_item_name(item);

    st->id = string_strdupz(chart_full_id);

    st->collection_modulo = rrdset_collection_modulo_init();

    st->parts.id = string_strdupz(ctr->id);
    st->parts.type = string_strdupz(ctr->type);
    st->parts.name = string_strdupz(ctr->name);

    st->family = (ctr->family && *ctr->family) ? rrd_string_strdupz(ctr->family) : rrd_string_strdupz(ctr->type);

    // A chart without a context cannot be linked to the contexts index, and then it cannot have dimensions.
    // Sanitizing may leave nothing (NULL) of a context that was given, e.g. a space or underscores only.
    st->context = rrd_string_strdupz(ctr->context);
    if(!st->context)
        st->context = rrd_string_strdupz(chart_full_id);
    if(unlikely(!st->context))
        // the id is truncated, so a very long type may leave nothing of it either
        st->context = string_strdupz("unknown");

    st->units = rrd_string_strdupz(ctr->units);
    st->title = rrd_string_strdupz(ctr->title);
    st->plugin_name = rrd_string_strdupz(ctr->plugin);
    st->module_name = rrd_string_strdupz(ctr->module);
    st->priority = ctr->priority;

    st->db.entries = (ctr->memory_mode != RRD_DB_MODE_DBENGINE) ? align_entries_to_pagesize(ctr->memory_mode, ctr->history_entries) : 5;
    st->update_every = ctr->update_every;
    if(unlikely(!rrdset_update_every_is_valid(st->update_every))) {
        nd_log_limit_static_global_var(erl, 1, 0);
        nd_log_limit(&erl, NDLS_DAEMON, NDLP_WARNING,
               "RRDSET: chart '%s' of host '%s' has invalid update every %d; using %d",
               chart_full_id, rrdhost_hostname(host), ctr->update_every, (int)nd_profile.update_every);
        st->update_every = nd_profile.update_every;
    }
    st->rrd_memory_mode = ctr->memory_mode;

    st->chart_type = ctr->chart_type;
    st->rrdhost = host;

    rrdset_stream_send_chart_slot_assign(st);

    spinlock_init(&st->data_collection_lock);

    st->flags =   RRDSET_FLAG_SYNC_CLOCK
                | RRDSET_FLAG_INDEXED_ID
                | RRDSET_FLAG_RECEIVER_REPLICATION_FINISHED
                | RRDSET_FLAG_SENDER_REPLICATION_FINISHED
        ;

    rw_spinlock_init(&st->alerts.spinlock);

    // Initialize replication stuck detection counter
    st->replication_empty_response_count = 0;

    // initialize the db tiers
    {
        // not st->chart_uuid: it is assigned in the react callback, after the chart is already published
        uint64_t seed = rrdset_storage_phase_seed(&host->host_id, chart_full_id);

        for(size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
            STORAGE_ENGINE *eng = st->rrdhost->db[tier].eng;
            if(!eng) continue;

            st->smg[tier] = storage_engine_metrics_group_get(eng->seb, host->db[tier].si, seed);
        }
    }

    rrddim_index_init(st);

    st->rrdvars = rrdvariables_create();
    st->rrdlabels = rrdlabels_create();
    rrdset_update_permanent_labels(st);

    st->green = NAN;
    st->red = NAN;

    rrdset_pluginsd_receive_slots_initialize(st);

    rrdset_flag_set(st, RRDSET_FLAG_PENDING_HEALTH_INITIALIZATION);
    rrdhost_flag_set(host, RRDHOST_FLAG_PENDING_HEALTH_INITIALIZATION);

    ctr->react_action = RRDSET_REACT_NEW;

    ml_chart_new(st);
}

// the destructor - runs when the last link to the chart goes, which is either its id index item or
// its name index item (a view sharing it): under that dictionary's write lock when its garbage
// collection frees the item (not under the name index's index lock: lookups by name proceed), or with no
// dictionary lock held when dictionary_del() frees an unreferenced one
static void rrdset_delete_callback(const DICTIONARY_ITEM *item __maybe_unused, void *rrdset, void *rrdhost __maybe_unused) {
    RRDSET *st = rrdset;

    rrdset_flag_clear(st, RRDSET_FLAG_INDEXED_ID);

    // Fallback release for a chart freed without rrdset_free(): rrdset_index_flush() when the host is
    // archived, or rrdset_index_destroy() when it is freed - both after its receiver has stopped, so
    // there is no next connection to take a unit from. rrdset_free() has already released while the
    // chart was indexed, so for it this finds IN_PROGRESS clear and does nothing.
    //
    // This may run under the dictionary write lock. rrdhost_receiver_replication_release() does only
    // atomic flag and counter transitions plus pulse_host_status(), which is lock-free (a CAS on
    // host->stream.pulse_state) - safe to call from here. Do NOT pass a 0 status to pulse_host_status()
    // from this context: that variant calls rrdhost_status(), which takes rrdhost_receiver_lock().
    rrdhost_receiver_replication_release(st, 0);

    rrdset_finalize_collection(st, false);

    rrdset_stream_send_chart_slot_release(st);

    rrdcalc_unlink_and_delete_all_rrdset_alerts(st);

    // ------------------------------------------------------------------------
    // the order of destruction is important here

    // 1. delete RRDVAR index after the above, to avoid triggering its garbage collector (they have references on this)
    rrdvariables_destroy(st->rrdvars);      // free all variables and destroy the rrdvar dictionary

    // 2. delete RRDDIMs, now their variables are not existing, so this is fast
    rrddim_index_destroy(st);                   // free all the dimensions and destroy the dimensions index

    // 3. this has to be after the dimensions are freed, but before labels are freed (contexts need the labels)
    rrdcontext_removed_rrdset(st);              // let contexts know

    // 4. destroy the chart labels
    rrdlabels_destroy(st->rrdlabels);  // destroy the labels, after letting the contexts know

    // 5. destroy the ml handle
    ml_chart_delete(st);

    // ------------------------------------------------------------------------
    // free it

    string_freez(st->id);
    string_freez(st->name);
    string_freez(st->parts.id);
    string_freez(st->parts.type);
    string_freez(st->parts.name);
    string_freez(st->family);
    string_freez(st->title);
    string_freez(st->units);
    string_freez(st->context);
    string_freez(st->plugin_name);
    string_freez(st->module_name);

    freez(st->exporting_flags);

    if(st->destroy_lock.locked)
        spinlock_unlock(&st->destroy_lock);

    memset(st, 0, sizeof(RRDSET));
}

// Re-intern a chart metadata field only when the incoming raw value differs from the
// already-stored one, and report whether it changed.
//
// *field holds the output of rrd_string_strdupz(), i.e. the sanitized form. So an exact
// match against the raw incoming string means sanitizing it is a no-op and interning it
// would hand back the very same STRING - the whole update is provably a no-op and can be
// skipped. A mismatch (including one that only sanitizing would resolve) falls through to
// the full path, so this is one-directional and cannot skip a real change.
//
// With keep_if_blank, a value with nothing left after sanitizing is treated like an empty
// one: as not given.
static inline bool rrdset_metadata_field_update(STRING **field, const char *value, bool keep_if_blank) {
    if(!value || !*value || string_strcmp(*field, value) == 0)
        return false;

    STRING *sanitized = rrd_string_strdupz(value);
    if(!sanitized && keep_if_blank)
        return false;

    STRING *old = *field;
    *field = sanitized;
    bool changed = (old != *field);
    string_freez(old);

    return changed;
}

// the item to be inserted, is already in the dictionary
// this callback deals with the situation, migrating the existing object to the new values
// the dictionary is write locked while this runs
static bool rrdset_conflict_callback(const DICTIONARY_ITEM *item __maybe_unused, void *rrdset, void *new_rrdset, void *constructor_data) {
    (void)new_rrdset; // it is NULL

    struct rrdset_constructor *ctr = constructor_data;
    RRDSET *st = rrdset;

    ctr->react_action = RRDSET_REACT_NONE;

    if (unlikely(st->priority != ctr->priority)) {
        st->priority = ctr->priority;
        ctr->react_action |= RRDSET_REACT_UPDATED;
    }

    if (unlikely(st->update_every != ctr->update_every)) {
        rrdset_set_update_every_s(st, ctr->update_every);
        ctr->react_action |= RRDSET_REACT_UPDATED;
    }

    if(rrdset_metadata_field_update(&st->plugin_name, ctr->plugin, false))
        ctr->react_action |= RRDSET_REACT_PLUGIN_UPDATED;

    if(rrdset_metadata_field_update(&st->module_name, ctr->module, false))
        ctr->react_action |= RRDSET_REACT_MODULE_UPDATED;

    if(rrdset_metadata_field_update(&st->title, ctr->title, false))
        ctr->react_action |= RRDSET_REACT_UPDATED;

    if(rrdset_metadata_field_update(&st->units, ctr->units, false))
        ctr->react_action |= RRDSET_REACT_UPDATED;

    if(rrdset_metadata_field_update(&st->family, ctr->family, false))
        ctr->react_action |= RRDSET_REACT_UPDATED;

    if(rrdset_metadata_field_update(&st->context, ctr->context, true))
        ctr->react_action |= RRDSET_REACT_UPDATED;

    if(st->chart_type != ctr->chart_type) {
        st->chart_type = ctr->chart_type;
        ctr->react_action |= RRDSET_REACT_UPDATED;
    }

    rrdset_update_permanent_labels(st);

    rrdset_flag_set(st, RRDSET_FLAG_SYNC_CLOCK);

    // Only ask health to re-evaluate this chart when something it cares about
    // actually changed. This callback runs on every re-registration of an
    // already-known chart, which on a parent is continuous: children re-send
    // chart definitions, and setting the flag unconditionally made health
    // re-run health_prototype_*_for_rrdset() for essentially every chart,
    // forever. Measured on an 806-node parent an hour after startup, with the
    // chart population stable: 2124 charts/s re-initialised, 32% of the health
    // thread.
    //
    // react_action is the right condition: every field this function mutates
    // sets it, and the permanent labels written just above are derived from
    // st->plugin_name / st->module_name, which are assigned earlier in this
    // function and already raise RRDSET_REACT_PLUGIN_UPDATED / _MODULE_UPDATED
    // when they change. So the labels cannot change while react_action is NONE.
    if(ctr->react_action != RRDSET_REACT_NONE) {
        rrdset_flag_set(st, RRDSET_FLAG_PENDING_HEALTH_INITIALIZATION);
        rrdhost_flag_set(st->rrdhost, RRDHOST_FLAG_PENDING_HEALTH_INITIALIZATION);
    }

    return ctr->react_action != RRDSET_REACT_NONE;
}

// this is called after all insertions/conflicts, with the dictionary unlocked, with a reference to RRDSET
// so, any actions requiring locks on other objects, should be placed here
static void rrdset_react_callback(const DICTIONARY_ITEM *item __maybe_unused, void *rrdset, void *constructor_data) {
    struct rrdset_constructor *ctr = constructor_data;
    RRDSET *st = rrdset;
    RRDHOST *host = st->rrdhost;

    st->collector_tid = gettid_cached();
    rrdset_touch_last_accessed_time_s(st);

    if(ctr->react_action & (RRDSET_REACT_NEW | RRDSET_REACT_PLUGIN_UPDATED | RRDSET_REACT_MODULE_UPDATED)) {
        if (ctr->react_action & RRDSET_REACT_NEW) {
            if(unlikely(rrdcontext_find_chart_uuid(st,  &st->chart_uuid)))
                uuid_generate(st->chart_uuid);
        }
        rrdset_flag_set(st, RRDSET_FLAG_METADATA_UPDATE);
        rrdhost_flag_set(host, RRDHOST_FLAG_METADATA_UPDATE);
    }

    rrdset_metadata_updated(st);
}

void rrdset_index_init(RRDHOST *host) {
    if(!host->rrdset_root_index) {
        host->rrdset_root_index = dictionary_create_advanced(DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE,
                                                             &dictionary_stats_category_rrdset, sizeof(RRDSET));

        dictionary_register_insert_callback(host->rrdset_root_index, rrdset_insert_callback, NULL);
        dictionary_register_conflict_callback(host->rrdset_root_index, rrdset_conflict_callback, NULL);
        dictionary_register_react_callback(host->rrdset_root_index, rrdset_react_callback, NULL);
        dictionary_register_delete_callback(host->rrdset_root_index, rrdset_delete_callback, host);
    }

    rrdset_index_byname_init(host);
}

void rrdset_index_flush(RRDHOST *host) {
    // empty the indexes but keep them allocated and the host pointers valid,
    // so that in-flight queries holding acquired charts can still release them
    // through rrdset_acquired_release() after the host is archived;
    // the indexes are destroyed only in rrdhost_free_unlinked(), after the
    // host has been removed from the indexes and cannot be found by new queries

    // flush the name index first (it is a view of the id index)
    dictionary_flush(host->rrdset_root_index_name);

    // then flush the id index
    dictionary_flush(host->rrdset_root_index);
}

void rrdset_index_destroy(RRDHOST *host) {
    // destroy the name index first
    dictionary_destroy(host->rrdset_root_index_name);
    host->rrdset_root_index_name = NULL;

    // destroy the id index last
    dictionary_destroy(host->rrdset_root_index);
    host->rrdset_root_index = NULL;
}

static inline const DICTIONARY_ITEM *rrdset_index_add_and_acquire(RRDHOST *host, const char *id, struct rrdset_constructor *st_ctr) {
    return dictionary_set_and_acquire_item_advanced(host->rrdset_root_index, id, -1, NULL, sizeof(RRDSET), st_ctr);
}

static inline void rrdset_index_del(RRDHOST *host, RRDSET *st) {
    if(rrdset_flag_check(st, RRDSET_FLAG_INDEXED_ID))
        dictionary_del(host->rrdset_root_index, rrdset_id(st));
}

static RRDSET *rrdset_index_find(RRDHOST *host, const char *id) {
    // TODO - the name index should have an acquired dictionary item, not just a pointer to RRDSET
    if (unlikely(!host->rrdset_root_index))
        return NULL;
    return dictionary_get(host->rrdset_root_index, id);
}

RRDSET *rrdset_find(RRDHOST *host, const char *id, bool include_obsolete) {
#ifdef NETDATA_INTERNAL_CHECKS
    if(unlikely(debug_flags & D_RRD_CALLS)) {
        RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
        netdata_log_debug(D_RRD_CALLS, "rrdset_find() for chart '%s' in host '%s'", id, string2str(identity.hostname));
        rrdhost_identity_release(&identity);
    }
#endif
    RRDSET *st = rrdset_index_find(host, id);

    if(st) {
        if(!include_obsolete && !rrdset_is_discoverable(st))
            return NULL;

        rrdset_touch_last_accessed_time_s(st);
    }

    return(st);
}

RRDSET *rrdset_find_bytype(RRDHOST *host, const char *type, const char *id, bool include_obsolete) {
#ifdef NETDATA_INTERNAL_CHECKS
    if(unlikely(debug_flags & D_RRD_CALLS)) {
        RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
        netdata_log_debug(D_RRD_CALLS, "rrdset_find_bytype() for chart '%s.%s' in host '%s'", type, id, string2str(identity.hostname));
        rrdhost_identity_release(&identity);
    }
#endif

    char buf[RRD_ID_LENGTH_MAX + 1];
    strncpyz(buf, type, RRD_ID_LENGTH_MAX - 1);
    strcat(buf, ".");
    int len = (int) strlen(buf);
    strncpyz(&buf[len], id, (size_t) (RRD_ID_LENGTH_MAX - len));

    return rrdset_find(host, buf, include_obsolete);
}

// acquire without side effects: obsolete charts are included and last_accessed is not touched,
// for internal users (health) that must not keep an obsolete chart from being freed
RRDSET_ACQUIRED *rrdset_acquire(RRDHOST *host, const char *id) {
    // the index stays allocated for the whole life of the host (archiving only
    // flushes it); this guard is defense-in-depth for callers racing with
    // rrdhost_free_unlinked()
    if (unlikely(!host->rrdset_root_index))
        return NULL;

    return (RRDSET_ACQUIRED *)dictionary_get_and_acquire_item(host->rrdset_root_index, id);
}

RRDSET_ACQUIRED *rrdset_find_and_acquire(RRDHOST *host, const char *id, bool include_obsolete) {
#ifdef NETDATA_INTERNAL_CHECKS
    if(unlikely(debug_flags & D_RRD_CALLS)) {
        RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
        netdata_log_debug(D_RRD_CALLS, "rrdset_find_and_acquire() for host %s, chart %s", string2str(identity.hostname), id);
        rrdhost_identity_release(&identity);
    }
#endif

    RRDSET_ACQUIRED *sta = rrdset_acquire(host, id);
    if(sta) {
        RRDSET *st = dictionary_acquired_item_value((const DICTIONARY_ITEM *)sta);
        if(st) {
            if(!include_obsolete && !rrdset_is_discoverable(st)) {
                dictionary_acquired_item_release(host->rrdset_root_index, (const DICTIONARY_ITEM *)sta);
                return NULL;
            }

            rrdset_touch_last_accessed_time_s(st);
        }
    }

    return sta;
}

RRDSET *rrdset_acquired_to_rrdset(RRDSET_ACQUIRED *rsa) {
    if(unlikely(!rsa))
        return NULL;

    return (RRDSET *) dictionary_acquired_item_value((const DICTIONARY_ITEM *)rsa);
}

void rrdset_acquired_release(RRDSET_ACQUIRED *rsa) {
    if(unlikely(!rsa))
        return;

    RRDSET *rs = rrdset_acquired_to_rrdset(rsa);
    dictionary_acquired_item_release(rs->rrdhost->rrdset_root_index, (const DICTIONARY_ITEM *)rsa);
}

RRDSET *rrdset_create_custom(
    RRDHOST *host
    , const char *type
    , const char *id
    , const char *name
    , const char *family
    , const char *context
    , const char *title
    , const char *units
    , const char *plugin
    , const char *module
    , long priority
    , int update_every
    , RRDSET_TYPE chart_type
    ,
    RRD_DB_MODE memory_mode
    , long history_entries
) {
    if(!type || !type[0])
        fatal("Cannot create rrd stats without a type: id '%s', name '%s', family '%s', context '%s', title '%s', units '%s', plugin '%s', module '%s'."
              , (id && *id)?id:"<unset>"
              , (name && *name)?name:"<unset>"
              , (family && *family)?family:"<unset>"
              , (context && *context)?context:"<unset>"
              , (title && *title)?title:"<unset>"
              , (units && *units)?units:"<unset>"
              , (plugin && *plugin)?plugin:"<unset>"
              , (module && *module)?module:"<unset>"
        );

    if(!id || !id[0])
        fatal("Cannot create rrd stats without an id: type '%s', name '%s', family '%s', context '%s', title '%s', units '%s', plugin '%s', module '%s'."
              , type
              , (name && *name)?name:"<unset>"
              , (family && *family)?family:"<unset>"
              , (context && *context)?context:"<unset>"
              , (title && *title)?title:"<unset>"
              , (units && *units)?units:"<unset>"
              , (plugin && *plugin)?plugin:"<unset>"
              , (module && *module)?module:"<unset>"
        );

    // ------------------------------------------------------------------------
    // check if it already exists

    char chart_full_id[RRD_ID_LENGTH_MAX + 1];
    snprintfz(chart_full_id, RRD_ID_LENGTH_MAX, "%s.%s", type, id);

    // ------------------------------------------------------------------------
    // allocate it

    netdata_log_debug(D_RRD_CALLS, "Creating RRD_STATS for '%s.%s'.", type, id);

    struct rrdset_constructor ctr;

    const DICTIONARY_ITEM *st_item = NULL;
    while(!st_item) {
        const DICTIONARY_ITEM *existing_item = dictionary_get_and_acquire_item(host->rrdset_root_index, chart_full_id);
        if(existing_item) {
            RRDSET *existing_st = dictionary_acquired_item_value(existing_item);
            if(spinlock_trylock(&existing_st->destroy_lock)) {
                rrdset_isnot_obsolete___safe_from_collector_thread(existing_st);
                spinlock_unlock(&existing_st->destroy_lock);
            }
            else {
#ifdef FSANITIZE_ADDRESS
                fprintf(stderr, "rrdset_create_custom() - chart '%s' of host '%s' is being deleted but we need it. Retrying...\n",
                        chart_full_id, rrdhost_hostname(host));
#endif
                dictionary_acquired_item_release(host->rrdset_root_index, existing_item);
                microsleep(1 * USEC_PER_MS);
                continue;
            }

            dictionary_acquired_item_release(host->rrdset_root_index, existing_item);
        }

        ctr = (struct rrdset_constructor){
            .host = host,
            .type = type,
            .id = id,
            .name = name,
            .family = family,
            .context = context,
            .title = title,
            .units = units,
            .plugin = plugin,
            .module = module,
            .priority = priority,
            .update_every = update_every,
            .chart_type = chart_type,
            .memory_mode = memory_mode,
            .history_entries = history_entries,
        };

        st_item = rrdset_index_add_and_acquire(host, chart_full_id, &ctr);

        if(unlikely(!st_item))
            // The index refused the insert, which only happens once
            // rrdset_index_destroy() has destroyed it - and that runs in
            // rrdhost_free_unlinked(), after collection on this host has been
            // stopped and the host unlinked. So we are being called with a
            // host that is already being freed: retrying can never succeed
            // (it would spin at 100% CPU forever) and we cannot return NULL,
            // because rrdset_create() callers dereference the result
            // unconditionally. The archive path only flushes the index, which
            // keeps accepting inserts, so this is never the benign case.
            fatal("RRDSET: chart '%s' of host '%s' cannot be created: the host's chart index is being destroyed. "
                  "A collector is still creating charts on a host that is being freed.",
                  chart_full_id, rrdhost_hostname(host));
    }

    RRDSET *st = dictionary_acquired_item_value(st_item);

    bool name_updated = false;
    if(!st->name) {
        st->name = rrdset_fix_name(host, chart_full_id, ctr.type, NULL, ctr.name);
        if(!st->name)
            st->name = rrdset_fix_name(host, chart_full_id, ctr.type, NULL, ctr.id);

        if(st->name) {
            name_updated = true;
            rrdset_index_add_name(host, st);
        }
    }
    else if(rrdset_reset_name(st, (name && *name) ? name : id) == 2)
        name_updated = true;

    if(name_updated) {
        rrdset_flag_set(st, RRDSET_FLAG_METADATA_UPDATE);
        rrdhost_flag_set(host, RRDHOST_FLAG_METADATA_UPDATE);
        rrdset_metadata_updated(st);
        // health re-evaluation on rename is queued by rrdset_reset_name() itself;
        // the branch above only assigns the initial name of a chart we just created,
        // which rrdset_insert_callback() has already flagged for initialization
    }

    dictionary_acquired_item_release(host->rrdset_root_index, st_item);
    return st;
}

void rrdset_free(RRDSET *st) {
    if(unlikely(!st)) return;

    // Release any receiver-replication contribution while the chart is still indexed, where the
    // connect/disconnect reset walk can see it. Once dictionary_del() unlinks it, the delete callback
    // may run later (a referenced item waits for garbage collection), possibly after the reset has
    // zeroed the accounting and the next connection has claimed - and its release would then take a
    // unit that connection owns.
    //
    // Under the receiver lock, which both resets hold: a release is a flag CAS and then a decrement,
    // and this one runs off the receiver's thread (the obsolete-chart cleanup), so without the lock it
    // could clear the flag before the reset walk, be preempted, and decrement after the reset zeroed
    // the word and the next connection claimed. Callers hold no rrdset dictionary lock here, and the
    // reset takes the receiver lock before the dictionary, so the order is the reset's.
    rrdhost_receiver_lock(st->rrdhost);
    rrdhost_receiver_replication_release(st, 0);
    rrdhost_receiver_unlock(st->rrdhost);

    rrdset_index_del_name(st->rrdhost, st);
    rrdset_index_del(st->rrdhost, st);
}
