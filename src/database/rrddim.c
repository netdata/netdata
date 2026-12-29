// SPDX-License-Identifier: GPL-3.0-or-later

#include "rrd.h"
#include "storage-engine.h"
#include "rrddim-collection.h"
#include "ram/rrddim_mem.h"

void rrddim_metadata_updated(RRDDIM *rd) {
    rrdcontext_updated_rrddim(rd);
    rrdset_metadata_updated(rd->rrdset);
}

// ----------------------------------------------------------------------------
// RRDDIM index

struct rrddim_constructor {
    RRDSET *st;
    const char *id;
    const char *name;
    collected_number multiplier;
    collected_number divisor;
    RRD_ALGORITHM algorithm;
    RRD_DB_MODE memory_mode;

    enum {
        RRDDIM_REACT_NONE    = 0,
        RRDDIM_REACT_NEW     = (1 << 0),
        RRDDIM_REACT_UPDATED = (1 << 2),
    } react_action;

};

static inline int32_t rrddim_normalize_divisor(int32_t divisor) {
    return divisor ? divisor : 1;
}

// isolated call to appear
// separate in statistics
static void *rrddim_alloc_db(size_t entries) {
    return callocz(entries, sizeof(storage_number));
}

// The update every to open the collect handle of a tier with. A tier whose update every does not fit
// (rrdset_tier_update_every_s() == 0) stores nothing for the chart (store_metric_at_tier()), but it still gets a
// handle, with the update every of a chart collected every second, so the handle never has a step of 0.
static uint32_t rrddim_tier_handle_update_every_s(RRDSET *st, size_t tier) {
    uint32_t tier_update_every = rrdset_tier_update_every_s(st, tier);
    return tier_update_every ? tier_update_every : st->rrdhost->db[tier].tier_grouping;
}

static void rrddim_reinitialize_collection(RRDDIM *rd) {
    RRDSET *st = rd->rrdset;

    for(size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
        // published under the same lock that finalizes it (rrddim_free), so a reader holding the tier
        // spinlock (storage_engine_store_page_time_to_close_s() callers) sees either NULL or a live handle
        spinlock_lock(&rd->tiers[tier].spinlock);
        if (!rd->tiers[tier].sch)
            rd->tiers[tier].sch =
                storage_metric_store_init(rd->tiers[tier].seb, rd->tiers[tier].smh, rrddim_tier_handle_update_every_s(st, tier), rd->rrdset->smg[tier]);
        spinlock_unlock(&rd->tiers[tier].spinlock);
    }
}

static void rrddim_insert_callback(const DICTIONARY_ITEM *item __maybe_unused, void *rrddim, void *constructor_data) {
    struct rrddim_constructor *ctr = constructor_data;
    RRDDIM *rd = rrddim;
    RRDSET *st = ctr->st;
    RRDHOST *host = st->rrdhost;

    spinlock_init(&rd->destroy_lock);

    rd->flags = RRDDIM_FLAG_NONE;

    rd->id = string_strdupz(ctr->id);
    rd->name = (ctr->name && *ctr->name)?rrd_string_strdupz(ctr->name):string_dup(rd->id);

    rd->algorithm = ctr->algorithm;
    rd->multiplier = ctr->multiplier;
    rd->divisor = rrddim_normalize_divisor(ctr->divisor);

    rd->rrdset = st;

    rd->stream.snd.dim_slot = __atomic_add_fetch(&st->stream.snd.dim_last_slot_used, 1, __ATOMIC_RELAXED);

    if(rrdset_flag_check(st, RRDSET_FLAG_STORE_FIRST))
        rd->collector.counter = 1;

    if(ctr->memory_mode == RRD_DB_MODE_RAM) {
        size_t entries = st->db.entries;
        if(!entries) entries = 5;

        rd->db.data = nd_mmap_advanced(NULL, entries * sizeof(storage_number), MAP_PRIVATE, 1, false, true, NULL);
        if(rd->db.data) {
            rd->db.memsize = entries * sizeof(storage_number);
            pulse_db_rrd_memory_add(rd->db.memsize);
        }
        else {
            netdata_log_info("Failed to use memory mode ram for chart '%s', dimension '%s', falling back to alloc", rrdset_name(st), rrddim_name(rd));
            ctr->memory_mode = RRD_DB_MODE_ALLOC;
        }
    }

    if(ctr->memory_mode == RRD_DB_MODE_ALLOC || ctr->memory_mode == RRD_DB_MODE_NONE) {
        size_t entries = st->db.entries;
        if(entries < 5) entries = 5;

        rd->db.data = rrddim_alloc_db(entries);
        rd->db.memsize = entries * sizeof(storage_number);
        pulse_db_rrd_memory_add(rd->db.memsize);
    }

    rd->rrd_memory_mode = ctr->memory_mode;

    nd_uuid_t uuid;
    if (unlikely(rrdcontext_find_dimension_uuid(st, rrddim_id(rd), &uuid)))
        uuid_generate(uuid);
    rd->uuid = uuidmap_create(uuid);

    // initialize the db tiers
    {
        size_t initialized = 0;
        for(size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
            STORAGE_ENGINE *eng = host->db[tier].eng;
            rd->tiers[tier].seb = eng->seb;
            rd->tiers[tier].tier_grouping = host->db[tier].tier_grouping;
            rd->tiers[tier].smh = eng->api.metric_get_or_create(rd, host->db[tier].si);
            spinlock_init(&rd->tiers[tier].spinlock);
            storage_point_unset(rd->tiers[tier].virtual_point);
            initialized++;

            // internal_error(true, "TIER GROUPING of chart '%s', dimension '%s' for tier %d is set to %d", rd->rrdset->name, rd->name, tier, rd->tiers[tier]->tier_grouping);
        }

        if(!initialized)
            netdata_log_error("Failed to initialize all db tiers for chart '%s', dimension '%s", rrdset_name(st), rrddim_name(rd));

        if(!rd->tiers[0].smh)
            netdata_log_error("Failed to initialize the first db tier for chart '%s', dimension '%s", rrdset_name(st), rrddim_name(rd));
    }

    // initialize data collection for all tiers
    {
        size_t initialized = 0;
        for (size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
            if (rd->tiers[tier].smh) {
                uint32_t tier_update_every = rrddim_tier_handle_update_every_s(st, tier);

                rd->tiers[tier].last_completed_point_flush_modulo = rrddim_collection_modulo(st, tier_update_every);

                rd->tiers[tier].sch =
                        storage_metric_store_init(rd->tiers[tier].seb, rd->tiers[tier].smh, tier_update_every, rd->rrdset->smg[tier]);

                initialized++;
            }
        }

        if(!initialized)
            netdata_log_error("Failed to initialize data collection for all db tiers for chart '%s', dimension '%s", rrdset_name(st), rrddim_name(rd));
    }

    // NOTE: the heterogeneity check has moved to rrddim_react_callback().
    // Running it here calls dfe_start_*() on st->rrddim_root_index while the
    // index write-lock of that dict is still held by the inserter — AB-BA
    // against svc_rrdset_archive_obsolete_dimensions() which holds items-write
    // and then calls dictionary_del() that wants index-write.

    // let the chart resync
    rrdset_flag_set(st, RRDSET_FLAG_SYNC_CLOCK);

    ml_dimension_new(rd);

    ctr->react_action = RRDDIM_REACT_NEW;

    internal_error(false, "RRDDIM: inserted dimension '%s' of chart '%s' of host '%s'",
                   rrddim_name(rd), rrdset_name(st), rrdhost_hostname(st->rrdhost));

}

bool rrddim_finalize_collection_and_check_retention(RRDDIM *rd) {
    ND_LOG_STACK lgs[] = {
        ND_LOG_FIELD_TXT(NDF_NIDL_NODE, rrdhost_hostname(rd->rrdset->rrdhost)),
        ND_LOG_FIELD_TXT(NDF_NIDL_CONTEXT, rrdset_context(rd->rrdset)),
        ND_LOG_FIELD_TXT(NDF_NIDL_INSTANCE, rrdset_name(rd->rrdset)),
        ND_LOG_FIELD_TXT(NDF_NIDL_DIMENSION, rrddim_name(rd)),
        ND_LOG_FIELD_END(),
    };
    ND_LOG_STACK_PUSH(lgs);

    size_t tiers_available = 0, tiers_said_no_retention = 0;

    for(size_t tier = 0; tier < nd_profile.storage_tiers ;tier++) {
        spinlock_lock(&rd->tiers[tier].spinlock);

        if(rd->tiers[tier].sch) {
            tiers_available++;

            if(tier > 0)
                store_metric_at_tier_flush_last_completed(rd, tier, &rd->tiers[tier]);

            if (storage_engine_store_finalize(rd->tiers[tier].sch))
                tiers_said_no_retention++;

            rd->tiers[tier].sch = NULL;
        }

        spinlock_unlock(&rd->tiers[tier].spinlock);
    }

    // return true if the dimension has retention in the db
    return (!tiers_said_no_retention || tiers_available > tiers_said_no_retention);
}

static void rrddim_delete_callback(const DICTIONARY_ITEM *item __maybe_unused, void *rrddim, void *rrdset) {
    RRDDIM *rd = rrddim;
    RRDSET *st = rrdset;
    RRDHOST *host = st->rrdhost;

    internal_error(false, "RRDDIM: deleting dimension '%s' of chart '%s' of host '%s'",
                   rrddim_name(rd), rrdset_name(st), rrdhost_hostname(host));

    rrdcontext_removed_rrddim(rd);

    ml_dimension_delete(rd);

    netdata_log_debug(D_RRD_CALLS, "rrddim_free() %s.%s", rrdset_name(st), rrddim_name(rd));

    // finalize collection first (tears down tier collect handles); its return
    // means "the db still has retention for this dimension".
    bool has_db_retention = rrddim_finalize_collection_and_check_retention(rd);

    // Delete the dimension's SQLite metadata when freeing it leaves no queryable
    // data behind:
    //   - dbengine: only when no on-disk retention remains;
    //   - ram/alloc/none: all use the in-memory rrddim storage backend, so data
    //     lives only in RAM and a freed dimension is always orphaned (the
    //     retention check above misreports these modes as retained).
    if ((rd->rrd_memory_mode == RRD_DB_MODE_DBENGINE && !has_db_retention) ||
        rd->rrd_memory_mode == RRD_DB_MODE_RAM ||
        rd->rrd_memory_mode == RRD_DB_MODE_ALLOC ||
        rd->rrd_memory_mode == RRD_DB_MODE_NONE) {
        metaqueue_delete_dimension_uuid(uuidmap_uuid_ptr(rd->uuid));
    }

    bool db_data_lifetime_transferred = false;

    for(size_t tier = 0; tier < nd_profile.storage_tiers;tier++) {
        spinlock_lock(&rd->tiers[tier].spinlock);
        if(rd->tiers[tier].smh) {
            STORAGE_ENGINE *eng = host->db[tier].eng;
            if(rd->tiers[tier].seb == STORAGE_ENGINE_BACKEND_RRDDIM)
                db_data_lifetime_transferred |= rrddim_metric_release_from_rrddim(rd->tiers[tier].smh, rd);
            else
                eng->api.metric_release(rd->tiers[tier].smh);
            rd->tiers[tier].smh = NULL;
        }
        spinlock_unlock(&rd->tiers[tier].spinlock);
    }

    if(rd->db.data && !db_data_lifetime_transferred) {
        pulse_db_rrd_memory_sub(rd->db.memsize);

        if(rd->rrd_memory_mode == RRD_DB_MODE_RAM)
            nd_munmap(rd->db.data, rd->db.memsize);
        else
            freez(rd->db.data);
    }

    string_freez(rd->id);
    string_freez(rd->name);
    uuidmap_free(rd->uuid);

    if(rd->destroy_lock.locked)
        spinlock_unlock(&rd->destroy_lock);

    memset(rd, 0, sizeof(RRDDIM));
}

static bool rrddim_conflict_callback(const DICTIONARY_ITEM *item __maybe_unused, void *rrddim, void *new_rrddim, void *constructor_data) {
    (void)new_rrddim; // it is NULL

    struct rrddim_constructor *ctr = constructor_data;
    RRDDIM *rd = rrddim;
    RRDSET *st = ctr->st;

    ctr->react_action = RRDDIM_REACT_NONE;

    int rc = rrddim_reset_name(st, rd, ctr->name);
    rc += rrddim_set_algorithm(st, rd, ctr->algorithm);
    rc += rrddim_set_multiplier(st, rd, ctr->multiplier);
    rc += rrddim_set_divisor(st, rd, ctr->divisor);

    rrddim_reinitialize_collection(rd);

    if(unlikely(rc))
        ctr->react_action = RRDDIM_REACT_UPDATED;

    return ctr->react_action == RRDDIM_REACT_UPDATED;
}

static void rrddim_react_callback(const DICTIONARY_ITEM *item __maybe_unused, void *rrddim, void *constructor_data) {
    struct rrddim_constructor *ctr = constructor_data;
    RRDDIM *rd = rrddim;
    RRDSET *st = ctr->st;

    if(ctr->react_action & (RRDDIM_REACT_UPDATED | RRDDIM_REACT_NEW)) {
        rrddim_flag_set(rd, RRDDIM_FLAG_METADATA_UPDATE);
        rrdhost_flag_set(rd->rrdset->rrdhost, RRDHOST_FLAG_METADATA_UPDATE);
    }

    if(ctr->react_action == RRDDIM_REACT_UPDATED) {
        // the chart needs to be updated to the parent
        rrdset_flag_set(st, RRDSET_FLAG_SYNC_CLOCK);
    }

    if(ctr->react_action & RRDDIM_REACT_NEW) {
        // heterogeneity check (in react not insert: insert still holds index-write).
        // compare and flag-set inside the loop body so td stays referenced via the
        // dfe iterator (no UAF after dfe_done). rd is in the items list by react
        // time, so skip td == rd.
        RRDDIM *td;
        dfe_start_read(st->rrddim_root_index, td) {
            if(td == rd)
                continue;

            if(td->algorithm != rd->algorithm
               || rrddim_scale_magnitude(td->multiplier) != rrddim_scale_magnitude(rd->multiplier)
               || rrddim_scale_magnitude(td->divisor)    != rrddim_scale_magnitude(rd->divisor)) {
                if(!rrdset_flag_check(st, RRDSET_FLAG_HETEROGENEOUS)) {
#ifdef NETDATA_INTERNAL_CHECKS
                    netdata_log_info("Dimension '%s' added on chart '%s' of host '%s' is not homogeneous to other dimensions already "
                         "present (algorithm is '%s' vs '%s', multiplier is %d vs %d, "
                         "divisor is %d vs %d).",
                         rrddim_name(rd),
                         rrdset_name(st),
                         rrdhost_hostname(st->rrdhost),
                         rrd_algorithm_name(rd->algorithm), rrd_algorithm_name(td->algorithm),
                         rd->multiplier, td->multiplier,
                         rd->divisor, td->divisor
                    );
#endif
                    rrdset_flag_set(st, RRDSET_FLAG_HETEROGENEOUS);
                }
            }
            break;
        }
        dfe_done(td);
    }

    rrddim_metadata_updated(rd);
}

size_t rrddim_size(void) {
    return sizeof(RRDDIM) + nd_profile.storage_tiers * sizeof(struct rrddim_tier);
}

void rrddim_index_init(RRDSET *st) {
    if(!st->rrddim_root_index) {
        st->rrddim_root_index = dictionary_create_advanced(DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE,
                                                           &dictionary_stats_category_rrddim, rrddim_size());

        dictionary_register_insert_callback(st->rrddim_root_index, rrddim_insert_callback, NULL);
        dictionary_register_conflict_callback(st->rrddim_root_index, rrddim_conflict_callback, NULL);
        dictionary_register_delete_callback(st->rrddim_root_index, rrddim_delete_callback, st);
        dictionary_register_react_callback(st->rrddim_root_index, rrddim_react_callback, st);
    }
}

void rrddim_index_destroy(RRDSET *st) {
    dictionary_destroy(st->rrddim_root_index);
    st->rrddim_root_index = NULL;
}

static inline const DICTIONARY_ITEM *rrddim_index_find_and_acquire(RRDSET *st, const char *id) {
    return dictionary_get_and_acquire_item(st->rrddim_root_index, id);
}

// ----------------------------------------------------------------------------
// RRDDIM - find a dimension

inline RRDDIM *rrddim_find(RRDSET *st, const char *id, bool include_obsolete) {
    netdata_log_debug(D_RRD_CALLS, "rrddim_find() for chart %s, dimension %s", rrdset_name(st), id);

    const DICTIONARY_ITEM *rd_item = rrddim_index_find_and_acquire(st, id);
    RRDDIM *rd = dictionary_acquired_item_value(rd_item);
    if(rd) {
        if(!include_obsolete && rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE) && !rrdset_is_discoverable(st))
            rd = NULL;
        else
            rrdset_touch_last_accessed_time_s(rd->rrdset);
    }

    dictionary_acquired_item_release(st->rrddim_root_index, rd_item);

    return rd;
}

inline RRDDIM_ACQUIRED *rrddim_find_and_acquire(RRDSET *st, const char *id, bool include_obsolete) {
    netdata_log_debug(D_RRD_CALLS, "rrddim_find_and_acquire() for chart %s, dimension %s", rrdset_name(st), id);

    RRDDIM_ACQUIRED *rda = (RRDDIM_ACQUIRED *)dictionary_get_and_acquire_item(st->rrddim_root_index, id);
    if(rda) {
        RRDDIM *rd = dictionary_acquired_item_value((const DICTIONARY_ITEM *)rda);
        if(!include_obsolete && rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE) && !rrdset_is_discoverable(st)) {
            dictionary_acquired_item_release(st->rrddim_root_index, (const DICTIONARY_ITEM *)rda);
            return NULL;
        }

        rrdset_touch_last_accessed_time_s(rd->rrdset);
    }

    return rda;
}

RRDDIM *rrddim_acquired_to_rrddim(RRDDIM_ACQUIRED *rda) {
    if(unlikely(!rda))
        return NULL;

    return (RRDDIM *) dictionary_acquired_item_value((const DICTIONARY_ITEM *)rda);
}

void rrddim_acquired_release(RRDDIM_ACQUIRED *rda) {
    if(unlikely(!rda))
        return;

    RRDDIM *rd = rrddim_acquired_to_rrddim(rda);
    dictionary_acquired_item_release(rd->rrdset->rrddim_root_index, (const DICTIONARY_ITEM *)rda);
}

// ----------------------------------------------------------------------------
// RRDDIM rename a dimension

inline int rrddim_reset_name(RRDSET *st __maybe_unused, RRDDIM *rd, const char *name) {
    if(unlikely(!name || !*name || !strcmp(rrddim_name(rd), name)))
        return 0;

    netdata_log_debug(D_RRD_CALLS, "rrddim_reset_name() from %s.%s to %s.%s", rrdset_name(st), rrddim_name(rd), rrdset_name(st), name);

    STRING *old = rd->name;
    rd->name = rrd_string_strdupz(name);
    string_freez(old);

    rrddim_metadata_updated(rd);

    return 1;
}

inline int rrddim_set_algorithm(RRDSET *st, RRDDIM *rd, RRD_ALGORITHM algorithm) {
    if(unlikely(rd->algorithm == algorithm))
        return 0;

    netdata_log_debug(D_RRD_CALLS, "Updating algorithm of dimension '%s/%s' from %s to %s", rrdset_id(st), rrddim_name(rd), rrd_algorithm_name(rd->algorithm), rrd_algorithm_name(algorithm));
    rd->algorithm = algorithm;
    rrddim_metadata_updated(rd);
    rrdset_flag_set(st, RRDSET_FLAG_HOMOGENEOUS_CHECK);
    rrdcontext_updated_rrddim_algorithm(rd);
    return 1;
}

inline int rrddim_set_multiplier(RRDSET *st, RRDDIM *rd, int32_t multiplier) {
    if(unlikely(rd->multiplier == multiplier))
        return 0;

    netdata_log_debug(D_RRD_CALLS, "Updating multiplier of dimension '%s/%s' from %d to %d",
          rrdset_id(st), rrddim_name(rd), rd->multiplier, multiplier);
    rd->multiplier = multiplier;
    rrddim_metadata_updated(rd);
    rrdset_flag_set(st, RRDSET_FLAG_HOMOGENEOUS_CHECK);
    rrdcontext_updated_rrddim_multiplier(rd);
    return 1;
}

inline int rrddim_set_divisor(RRDSET *st, RRDDIM *rd, int32_t divisor) {
    divisor = rrddim_normalize_divisor(divisor);

    if(unlikely(rd->divisor == divisor))
        return 0;

    netdata_log_debug(D_RRD_CALLS, "Updating divisor of dimension '%s/%s' from %d to %d",
          rrdset_id(st), rrddim_name(rd), rd->divisor, divisor);
    rd->divisor = divisor;
    rrddim_metadata_updated(rd);
    rrdset_flag_set(st, RRDSET_FLAG_HOMOGENEOUS_CHECK);
    rrdcontext_updated_rrddim_divisor(rd);
    return 1;
}

// ----------------------------------------------------------------------------

time_t rrddim_last_entry_s_of_tier(RRDDIM *rd, size_t tier) {
    if(unlikely(!rd))
        return 0;

    if(unlikely(tier >= nd_profile.storage_tiers || !rd->tiers[tier].smh))
        return 0;

    return storage_engine_latest_time_s(rd->tiers[tier].seb, rd->tiers[tier].smh);
}

// get the timestamp of the last entry in the round-robin database
time_t rrddim_last_entry_s(RRDDIM *rd) {
    if(unlikely(!rd))
        return 0;

    time_t latest_time_s = rrddim_last_entry_s_of_tier(rd, 0);

    for(size_t tier = 1; tier < nd_profile.storage_tiers;tier++) {
        if(unlikely(!rd->tiers[tier].smh)) continue;

        time_t t = rrddim_last_entry_s_of_tier(rd, tier);
        if(t > latest_time_s)
            latest_time_s = t;
    }

    return latest_time_s;
}

time_t rrddim_first_entry_s_of_tier(RRDDIM *rd, size_t tier) {
    if(unlikely(!rd))
        return 0;

    if(unlikely(tier >= nd_profile.storage_tiers || !rd->tiers[tier].smh))
        return 0;

    return storage_engine_oldest_time_s(rd->tiers[tier].seb, rd->tiers[tier].smh);
}

time_t rrddim_first_entry_s(RRDDIM *rd) {
    if(unlikely(!rd))
        return 0;

    time_t oldest_time_s = 0;

    for(size_t tier = 0; tier < nd_profile.storage_tiers;tier++) {
        time_t t = rrddim_first_entry_s_of_tier(rd, tier);
        if(t != 0 && (oldest_time_s == 0 || t < oldest_time_s))
            oldest_time_s = t;
    }

    return oldest_time_s;
}

RRDDIM *rrddim_add_custom(RRDSET *st
                          , const char *id
                          , const char *name
                          , collected_number multiplier
                          , collected_number divisor
                          , RRD_ALGORITHM algorithm
                          ,
    RRD_DB_MODE memory_mode
                          ) {

    // The dimension index refuses an insert without a name, so the loop below
    // would report it as index destruction. Name the real fault instead, as
    // rrdset_create_custom() does for a chart without an id.
    if(unlikely(!id || !*id))
        fatal("RRDDIM: cannot add a dimension without an id to chart '%s' on host '%s' (name '%s').",
              rrdset_id(st), rrdhost_hostname(st->rrdhost), (name && *name) ? name : "<unset>");

    RRDDIM *rd = NULL;
    while(!rd) {
        const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(st->rrddim_root_index, id);
        if(item) {
            RRDDIM *existing_rd = dictionary_acquired_item_value(item);
            if(spinlock_trylock(&existing_rd->destroy_lock)) {
                rrddim_isnot_obsolete___safe_from_collector_thread(st, existing_rd);
                spinlock_unlock(&existing_rd->destroy_lock);
            }
            else {
                dictionary_acquired_item_release(st->rrddim_root_index, item);
                microsleep(1 * USEC_PER_MS);
                continue;
            }

            dictionary_acquired_item_release(st->rrddim_root_index, item);
        }

        struct rrddim_constructor tmp = {
            .st = st,
            .id = id,
            .name = name,
            .multiplier = multiplier,
            .divisor = divisor,
            .algorithm = algorithm,
            .memory_mode = memory_mode,
        };

        rd = dictionary_set_advanced(st->rrddim_root_index, tmp.id, -1, NULL, rrddim_size(), &tmp);

        if(unlikely(!rd))
            // With a valid id, the index refuses the insert only once
            // rrddim_index_destroy() has destroyed it - and that runs from
            // rrdset_free(), i.e. this chart is already being freed. Retrying
            // can never succeed: the loop above would spin at 100% CPU forever
            // on a dictionary that refuses every insert. Returning NULL is not
            // an option either - rrddim_add() callers dereference the result
            // unconditionally (the usual idiom is rrddim_set_by_pointer() on
            // the very next line), so this mirrors rrdset_create_custom().
            fatal("RRDDIM: dimension '%s' of chart '%s' on host '%s' cannot be created: "
                  "the chart's dimension index is being destroyed. "
                  "A collector is still adding dimensions to a chart that is being freed.",
                  id, rrdset_id(st), rrdhost_hostname(st->rrdhost));
    }

    return(rd);
}

// ----------------------------------------------------------------------------
// RRDDIM remove / free a dimension

void rrddim_free(RRDSET *st, RRDDIM *rd) {
    dictionary_del(st->rrddim_root_index, string2str(rd->id));
}


// ----------------------------------------------------------------------------
// RRDDIM - set dimension options

int rrddim_hide(RRDSET *st, const char *id) {
    netdata_log_debug(D_RRD_CALLS, "rrddim_hide() for chart %s, dimension %s", rrdset_name(st), id);

    RRDHOST *host = st->rrdhost;

    RRDDIM *rd = rrddim_find(st, id, true);
    if(unlikely(!rd)) {
        netdata_log_error("Cannot find dimension with id '%s' on stats '%s' (%s) on host '%s'.", id, rrdset_name(st), rrdset_id(st), rrdhost_hostname(host));
        return 1;
    }
    if (!rrddim_flag_check(rd, RRDDIM_FLAG_META_HIDDEN)) {
        rrddim_flag_set(rd, RRDDIM_FLAG_META_HIDDEN | RRDDIM_FLAG_METADATA_UPDATE);
        rrdhost_flag_set(rd->rrdset->rrdhost, RRDHOST_FLAG_METADATA_UPDATE);
    }

    rrddim_option_set(rd, RRDDIM_OPTION_HIDDEN);
    rrdcontext_updated_rrddim_flags(rd);
    rrdset_metadata_updated(st);
    return 0;
}

int rrddim_unhide(RRDSET *st, const char *id) {
    netdata_log_debug(D_RRD_CALLS, "rrddim_unhide() for chart %s, dimension %s", rrdset_name(st), id);

    RRDHOST *host = st->rrdhost;
    RRDDIM *rd = rrddim_find(st, id, true);
    if(unlikely(!rd)) {
        netdata_log_error("Cannot find dimension with id '%s' on stats '%s' (%s) on host '%s'.", id, rrdset_name(st), rrdset_id(st), rrdhost_hostname(host));
        return 1;
    }
    if (rrddim_flag_check(rd, RRDDIM_FLAG_META_HIDDEN)) {
        rrddim_flag_clear(rd, RRDDIM_FLAG_META_HIDDEN);
        rrddim_flag_set(rd, RRDDIM_FLAG_METADATA_UPDATE);
        rrdhost_flag_set(rd->rrdset->rrdhost, RRDHOST_FLAG_METADATA_UPDATE);
    }

    rrddim_option_clear(rd, RRDDIM_OPTION_HIDDEN);
    rrdcontext_updated_rrddim_flags(rd);
    rrdset_metadata_updated(st);
    return 0;
}

inline void rrddim_is_obsolete___safe_from_collector_thread(RRDSET *st, RRDDIM *rd) {
    // Already obsolete - there is no transition to make, and bumping RRDSET.version again would
    // re-send the whole chart definition upstream. pluginsd_dimension() calls this on every
    // DIMENSION line carrying the "obsolete" option, so a child that keeps declaring a dimension
    // obsolete would otherwise re-announce its chart forever.
    // Skipping the housekeeping flag re-raise is safe: svc_rrdset_archive_obsolete_dimensions()
    // (daemon/service.c) re-sets RRDSET_FLAG_OBSOLETE_DIMENSIONS itself whenever a candidate could
    // not be archived in a pass, so cleanup does not depend on the collector re-raising it.
    // Mirrors rrdset_is_obsolete___safe_from_collector_thread(), which has always been guarded.
    if(unlikely(rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE)))
        return;

    netdata_log_debug(D_RRD_CALLS, "rrddim_is_obsolete___safe_from_collector_thread() for chart %s, dimension %s", rrdset_name(st), rrddim_name(rd));

    rrddim_flag_set(rd, RRDDIM_FLAG_OBSOLETE);
    rrdset_flag_set(st, RRDSET_FLAG_OBSOLETE_DIMENSIONS);
    rrdhost_flag_set(st->rrdhost, RRDHOST_FLAG_PENDING_OBSOLETE_DIMENSIONS);
    rrdcontext_updated_rrddim_flags(rd);
    rrdset_metadata_updated(st);
}

inline void rrddim_isnot_obsolete___safe_from_collector_thread(RRDSET *st __maybe_unused, RRDDIM *rd) {
    // Nothing to clear when the dimension is not obsolete - and doing the work anyway is not free:
    // rrdset_metadata_updated() bumps RRDSET.version, which makes rrdset_check_upstream_exposed()
    // false and re-sends the entire chart definition (incl. every chart label) to the parent. The
    // hot callers (rrddim_add_custom(), pluginsd_dimension()) reach this on every collection step,
    // so without this guard every collected dimension re-announces its chart, forever.
    // This mirrors rrdset_isnot_obsolete___safe_from_collector_thread(), which has always been guarded.
    // Skipping rrddim_reinitialize_collection() here is safe: the hot callers that pass a
    // non-obsolete dimension (rrddim_add_custom(), pluginsd_dimension()) have just run it via
    // rrddim_conflict_callback() in the rrddim_add() that precedes them, and it is idempotent
    // anyway (it only fills rd->tiers[].sch when NULL). The callers that revive a genuinely
    // obsolete dimension (pluginsd_set_v2(), rrdset_done()) already test RRDDIM_FLAG_OBSOLETE
    // themselves, so this guard never fires for them and the full body below runs.
    if(likely(!rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE)))
        return;

    netdata_log_debug(D_RRD_CALLS, "rrddim_isnot_obsolete___safe_from_collector_thread() for chart %s, dimension %s", rrdset_name(st), rrddim_name(rd));

    rrddim_flag_clear(rd, RRDDIM_FLAG_OBSOLETE);
    rrddim_reinitialize_collection(rd);
    rrdcontext_updated_rrddim_flags(rd);
    rrdset_metadata_updated(st);
}

// Revive an obsolete dimension that is collected again. The caller must hold a reference to it.
// A busy destroy_lock does not mean the dimension is being freed: contexts and queries hold it briefly while they
// read the dimension - wait for them. But when the reaper counted the references before the caller took its own, it
// may be freeing the dimension: destroy_lock is then released only when the dimension is freed, which the caller's
// reference prevents. In that case false is returned and the caller must release the dimension.
bool rrddim_revive_obsolete___safe_from_collector_thread(RRDSET *st, RRDDIM *rd) {
    while(!spinlock_trylock(&rd->destroy_lock)) {
        if(unlikely(rrddim_flag_check(rd, RRDDIM_FLAG_DELETE_COMMITTED)))
            return false;

        tinysleep();
    }

    rrddim_isnot_obsolete___safe_from_collector_thread(st, rd);
    spinlock_unlock(&rd->destroy_lock);
    return true;
}

// ----------------------------------------------------------------------------
// RRDDIM - collect values for a dimension

inline collected_number rrddim_set_by_pointer(RRDSET *st, RRDDIM *rd, collected_number value) {
    struct timeval now;
    now_realtime_timeval(&now);

    return rrddim_timed_set_by_pointer(st, rd, now, value);
}

// Sets the collected value for this dimension.
// Returns the *previous* cycle's collected value (last_collected_value), not the current one.
NETDATA_DOUBLE rrddim_set_by_pointer_double(RRDSET *st, RRDDIM *rd, NETDATA_DOUBLE value) {
    struct timeval now;
    now_realtime_timeval(&now);

    // For float dims, store exact; for int dims, keep int semantics
    if(rrddim_is_float(rd)) {
        rd->collector.last_collected_time = now;
        rrddim_set_collected_float(rd, value);
        rrddim_set_updated(rd);
        rd->collector.counter++;

        NETDATA_DOUBLE v = value >= 0 ? value : -value;
        if(unlikely(v > rrddim_collected_max_as_double(rd)))
            rrddim_set_collected_max_float(rd, v);

        return rrddim_last_collected_as_double(rd);
    }

    return (NETDATA_DOUBLE)rrddim_timed_set_by_pointer(st, rd, now, (collected_number)value);
}

collected_number rrddim_timed_set_by_pointer(RRDSET *st __maybe_unused, RRDDIM *rd, struct timeval collected_time, collected_number value) {
    netdata_log_debug(D_RRD_CALLS, "rrddim_set_by_pointer() for chart %s, dimension %s, value " COLLECTED_NUMBER_FORMAT, rrdset_name(st), rrddim_name(rd), value);

    rd->collector.last_collected_time = collected_time;
    if(rrddim_is_float(rd))
        rrddim_set_collected_float(rd, (NETDATA_DOUBLE)value);
    else
        rrddim_set_collected_int(rd, value);
    rrddim_set_updated(rd);
    rd->collector.counter++;

//    spinlock_lock(&st->rrdhost->accounting.spinlock);
//    Pvoid_t *Pvalue = JudyLIns(&st->rrdhost->accounting.JudySecL, (Word_t) collected_time.tv_sec, PJE0);
//    if (Pvalue)
//        *((int64_t *)Pvalue) = *((int64_t *)Pvalue) + 1;
//    spinlock_unlock(&st->rrdhost->accounting.spinlock);

    rrddim_update_collected_max_from_int(rd, value);
    // For int dims return the last collected int; for float dims the integer return is meaningless, so return 0 to avoid truncation misuse.
    if(rrddim_is_float(rd))
        return 0;
    return rd->collector.collected.i.last_collected_value;
}


collected_number rrddim_set(RRDSET *st, const char *id, collected_number value) {
    RRDHOST *host = st->rrdhost;
    RRDDIM *rd = rrddim_find_active(st, id);
    if(unlikely(!rd)) {
        netdata_log_error("Cannot find dimension with id '%s' on stats '%s' (%s) on host '%s'.", id, rrdset_name(st), rrdset_id(st), rrdhost_hostname(host));
        return 0;
    }

    return rrddim_set_by_pointer(st, rd, value);
}
