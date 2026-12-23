// SPDX-License-Identifier: GPL-3.0-or-later

#include "rrdcontext-internal.h"

inline const char *rrdmetric_acquired_id(RRDMETRIC_ACQUIRED *rma) {
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);
    return string2str(rm->id);
}

inline STRING *rrdmetric_acquired_id_dup(RRDMETRIC_ACQUIRED *rma) {
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);
    return string_dup(rm->id);
}

// The id never changes, but the name is replaced while the metric is in use (rrdmetric_conflict_callback())
// and the replaced string is freed. Holding the metric does not keep its current name alive: readers take
// their own reference under the instance spinlock, which the writer holds while it swaps it.
STRING *rrdmetric_acquired_name_dup(RRDMETRIC_ACQUIRED *rma) {
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);
    spinlock_lock(&rm->ri->spinlock);
    STRING *name = string_dup(rm->name);
    spinlock_unlock(&rm->ri->spinlock);
    return name;
}

inline NETDATA_DOUBLE rrdmetric_acquired_last_stored_value(RRDMETRIC_ACQUIRED *rma) {
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);
    RRDDIM *rd = rrdmetric_rrddim_get_and_lock(rm);
    if(rd) {
        NETDATA_DOUBLE last_stored_value = rd->collector.last_stored_value;
        rrdmetric_rrddim_unlock(rd);
        return last_stored_value;
    }

    return NAN;
}

// The same classification the query makes (query_target.c): read from the
// RRDMETRIC's published algorithm, so a caller deciding units outside the
// query path cannot disagree with the query about what it just summed.
inline bool rrdmetric_acquired_stored_as_rates(RRDMETRIC_ACQUIRED *rma) {
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);
    return rrdmetric_algorithm_atomic_load(rm) == RRD_ALGORITHM_INCREMENTAL;
}

inline bool rrdmetric_acquired_belongs_to_instance(RRDMETRIC_ACQUIRED *rma, RRDINSTANCE_ACQUIRED *ria) {
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);
    RRDINSTANCE *ri = rrdinstance_acquired_value(ria);
    return rm->ri == ri;
}

inline time_t rrdmetric_acquired_first_entry(RRDMETRIC_ACQUIRED *rma) {
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);
    return rm->first_time_s;
}

inline time_t rrdmetric_acquired_last_entry(RRDMETRIC_ACQUIRED *rma) {
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);

    if(rrd_flag_is_collected(rm))
        return 0;

    return rm->last_time_s;
}

// ----------------------------------------------------------------------------
// RRDMETRIC

// free the contents of RRDMETRIC.
// RRDMETRIC itself is managed by DICTIONARY - no need to free it here.
static void rrdmetric_free(RRDMETRIC *rm) {
    string_freez(rm->id);
    string_freez(rm->name);
    uuidmap_free(rm->uuid);

    rm->id = NULL;
    rm->name = NULL;
    rm->ri = NULL;
    rm->uuid = 0;
}

// called when this rrdmetric is inserted to the rrdmetrics dictionary of a rrdinstance
// the constructor of the rrdmetric object
static void rrdmetric_insert_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *rrdinstance) {
    RRDMETRIC *rm = value;

    // link it to its parent
    rm->ri = rrdinstance;

    // remove flags that we need to figure out at runtime
    rm->flags = rm->flags & RRD_FLAGS_ALLOWED_EXTERNALLY_ON_NEW_OBJECTS; // no need for atomics

    // update the count of metrics
    __atomic_add_fetch(&rm->ri->rc->rrdhost->rrdctx.metrics_count, 1, __ATOMIC_RELAXED);

    // signal the react callback to do the job
    rrd_flag_set_updated(rm, RRD_FLAG_UPDATE_REASON_NEW_OBJECT);
}

// called when this rrdmetric is deleted from the rrdmetrics dictionary of a rrdinstance
// the destructor of the rrdmetric object
static void rrdmetric_delete_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *rrdinstance __maybe_unused) {
    RRDMETRIC *rm = value;

    internal_error(rrdmetric_rrddim_atomic_load(rm), "RRDMETRIC: '%s' is freed but there is a RRDDIM linked to it.", string2str(rm->id));

    // update the count of metrics
    __atomic_sub_fetch(&rm->ri->rc->rrdhost->rrdctx.metrics_count, 1, __ATOMIC_RELAXED);

    // free the resources
    rrdmetric_free(rm);
}

// called when the same rrdmetric is inserted again to the rrdmetrics dictionary of a rrdinstance
// while this is called, the dictionary is write locked, but there may be other users of the object
static bool rrdmetric_conflict_callback(const DICTIONARY_ITEM *item __maybe_unused, void *old_value, void *new_value, void *rrdinstance __maybe_unused) {
    RRDMETRIC *rm     = old_value;
    RRDMETRIC *rm_new = new_value;
    rm_new->ri = rm->ri;

    internal_error(rm->id != rm_new->id,
                   "RRDMETRIC: '%s' cannot change id to '%s'",
                   string2str(rm->id), string2str(rm_new->id));

    spinlock_lock(&rm->ri->spinlock);
    if(rm->uuid != rm_new->uuid) {
#ifdef NETDATA_INTERNAL_CHECKS
        // a metric that gave its uuid away (rrdmetric_give_uuid_away()) has none: it is reported as zeros
        nd_uuid_t old_uuid, new_uuid;
        uuidmap_uuid(rm->uuid, old_uuid);
        uuidmap_uuid(rm_new->uuid, new_uuid);

        char uuid1[UUID_STR_LEN], uuid2[UUID_STR_LEN];
        uuid_unparse(old_uuid, uuid1);
        uuid_unparse(new_uuid, uuid2);

        time_t old_first_time_s = rm->first_time_s;
        time_t old_last_time_s = rm->last_time_s;
        time_t new_first_time_s = rm_new->first_time_s;
        time_t new_last_time_s = rm_new->last_time_s;

        internal_error(true,
                       "RRDMETRIC: '%s' of instance '%s' of host '%s' changed UUID from '%s' (retention %" PRId64 " to %" PRId64 ", %" PRId64 " secs) to '%s' (retention %" PRId64 " to %" PRId64 ", %" PRId64 " secs)"
                       , string2str(rm->id)
                       , string2str(rm->ri->id)
                       , rm->ri->rc->rrdhost->machine_guid
                       , uuid1, (int64_t)old_first_time_s, (int64_t)old_last_time_s, (int64_t)(old_last_time_s - old_first_time_s)
                       , uuid2, (int64_t)new_first_time_s, (int64_t)new_last_time_s, (int64_t)(new_last_time_s - new_first_time_s)
                       );
#endif

        // atomic: read without the dictionary lock through rrdmetric_uuid_id()
        rm_new->uuid = __atomic_exchange_n(&rm->uuid, rm_new->uuid, __ATOMIC_RELAXED);
        rrd_flag_set_updated(rm, RRD_FLAG_UPDATE_REASON_CHANGED_METADATA);

        // it gave its uuid away and gets one again, with the samples stored under it: it is no longer deleted
        if(!rm_new->uuid)
            rrdmetric_set_archived(rm);
    }

    // a dimension re-created with the same id takes the metric over, even while the old dimension still
    // exists: the old dimension's teardown (rrdmetric_rrddim_is_freed()) then finds it is no longer the owner
    RRDDIM *rd = rrdmetric_rrddim_atomic_load(rm);
    RRDDIM *rd_new = rrdmetric_rrddim_atomic_load(rm_new);

    if(rd != rd_new) {
        rrdmetric_rrddim_atomic_store(rm, rd_new);

        if(rd && rd_new)
            rrd_flag_set_updated(rm, RRD_FLAG_UPDATE_REASON_CHANGED_LINKING);
    }

    // readers take their references to the name under the instance spinlock (rrdmetric_acquired_name_dup()),
    // before the old one is released with rm_new
    if(rm->name != rm_new->name) {
        SWAP(rm->name, rm_new->name);
        rrd_flag_set_updated(rm, RRD_FLAG_UPDATE_REASON_CHANGED_METADATA);
    }

    // with the owner: rrdmetric_updated_rrddim_algorithm() checks the owner under the same lock
    if(rrdmetric_algorithm_atomic_load(rm) != rm_new->algorithm) {
        rrdmetric_algorithm_atomic_store(rm, rm_new->algorithm);
        rrd_flag_set_updated(rm, RRD_FLAG_UPDATE_REASON_CHANGED_METADATA);
    }

    spinlock_unlock(&rm->ri->spinlock);

    if(!rm->first_time_s || (rm_new->first_time_s && rm_new->first_time_s < rm->first_time_s)) {
        rm->first_time_s = rm_new->first_time_s;
        rrd_flag_set_updated(rm, RRD_FLAG_UPDATE_REASON_CHANGED_FIRST_TIME_T);
    }

    if(!rm->last_time_s || (rm_new->last_time_s && rm_new->last_time_s > rm->last_time_s)) {
        rm->last_time_s = rm_new->last_time_s;
        rrd_flag_set_updated(rm, RRD_FLAG_UPDATE_REASON_CHANGED_LAST_TIME_T);
    }

    rrd_flag_set(rm, rm_new->flags & RRD_FLAGS_ALLOWED_EXTERNALLY_ON_NEW_OBJECTS); // no needs for atomics on rm_new

    if(rrd_flag_is_collected(rm) && rrd_flag_is_archived(rm))
        rrdmetric_set_collected(rm);

    if(rrd_flag_check(rm, RRD_FLAG_UPDATED))
        rrd_flag_set(rm, RRD_FLAG_UPDATE_REASON_UPDATED_OBJECT);

    rrdmetric_free(rm_new);

    // the react callback will continue from here
    return rrd_flag_is_updated(rm);
}

// this is called after the insert or the conflict callbacks,
// but the dictionary is now unlocked
static void rrdmetric_react_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *rrdinstance __maybe_unused) {
    RRDMETRIC *rm = value;
    rrdmetric_trigger_updates(rm);
}

void rrdmetrics_create_in_rrdinstance(RRDINSTANCE *ri) {
    if(unlikely(!ri)) return;
    if(likely(ri->rrdmetrics)) return;

    ri->rrdmetrics = dictionary_create_advanced(DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE,
                                                &dictionary_stats_category_rrdcontext, sizeof(RRDMETRIC));

    dictionary_register_insert_callback(ri->rrdmetrics, rrdmetric_insert_callback, ri);
    dictionary_register_delete_callback(ri->rrdmetrics, rrdmetric_delete_callback, ri);
    dictionary_register_conflict_callback(ri->rrdmetrics, rrdmetric_conflict_callback, ri);
    dictionary_register_react_callback(ri->rrdmetrics, rrdmetric_react_callback, ri);
}

void rrdmetrics_destroy_from_rrdinstance(RRDINSTANCE *ri) {
    if(unlikely(!ri || !ri->rrdmetrics)) return;
    dictionary_destroy(ri->rrdmetrics);
    ri->rrdmetrics = NULL;
}

// trigger post-processing of the rrdmetric, escalating changes to the rrdinstance it belongs
void rrdmetric_trigger_updates(RRDMETRIC *rm) {
    if(unlikely(rrd_flag_is_collected(rm)) && (!rrdmetric_rrddim_atomic_load(rm) || rrd_flag_check(rm, RRD_FLAG_UPDATE_REASON_DISCONNECTED_CHILD)))
        rrdmetric_set_archived(rm);

    if(rrd_flag_is_updated(rm) || !rrd_flag_check(rm, RRD_FLAG_LIVE_RETENTION)) {
        rrd_flag_set_updated(rm->ri, RRD_FLAG_UPDATE_REASON_TRIGGERED);
        rrdcontext_add_to_pp_queue(rm->ri->rc);
    }
}

// ----------------------------------------------------------------------------
// RRDMETRIC HOOKS ON RRDDIM

ALWAYS_INLINE void rrdmetric_not_collected_rrddim(RRDDIM *rd) {
    rd->rrdcontexts.collected = false;
}

void rrdmetric_from_rrddim(RRDDIM *rd) {
    if(unlikely(!rd->rrdset))
        fatal("RRDMETRIC: rrddim '%s' does not have a rrdset.", rrddim_id(rd));

    if(unlikely(!rd->rrdset->rrdhost))
        fatal("RRDMETRIC: rrdset '%s' does not have a rrdhost", rrdset_id(rd->rrdset));

    if(unlikely(!rd->rrdset->rrdcontexts.rrdinstance))
        fatal("RRDMETRIC: rrdset '%s' does not have a rrdinstance", rrdset_id(rd->rrdset));

    RRDINSTANCE *ri = rrdinstance_acquired_value(rd->rrdset->rrdcontexts.rrdinstance);

    RRDMETRIC trm = {
            .uuid = uuidmap_dup(rd->uuid),
            .id = string_dup(rd->id),
            .name = string_dup(rd->name),
            .flags = RRD_FLAG_NONE, // no need for atomics
            .rrddim = rd,
            .algorithm = rd->algorithm,
    };

    RRDMETRIC_ACQUIRED *rma = (RRDMETRIC_ACQUIRED *)dictionary_set_and_acquire_item(ri->rrdmetrics, string2str(trm.id), &trm, sizeof(trm));
    if(unlikely(!rma)) {
        // the metrics dictionary is being destroyed; the insert callback never
        // ran, so free what we duplicated above (mirrors rrdmetric_free()) and
        // keep the existing link untouched
        string_freez(trm.id);
        string_freez(trm.name);
        uuidmap_free(trm.uuid);
        return;
    }

    if(rd->rrdcontexts.rrdmetric)
        rrdmetric_release(rd->rrdcontexts.rrdmetric);

    rd->rrdcontexts.rrdmetric = rma;
    rrdmetric_not_collected_rrddim(rd);
}

// The chart of a metric changed context: the samples stored under the uuid of the metric belong to the metric of the
// new context from now on. The old metric gives its uuid away, or it finds these samples again and never goes.
// The caller holds the spinlock of the instance and checked who owns the metric.
void rrdmetric_give_uuid_away(RRDMETRIC *rm) {
    rrdmetric_set_deleted_overwrite(rm, RRD_FLAG_UPDATED|RRD_FLAG_LIVE_RETENTION|RRD_FLAG_UPDATE_REASON_UNUSED|RRD_FLAG_UPDATE_REASON_ZERO_RETENTION);
    rrdmetric_rrddim_atomic_store(rm, NULL);

    // atomic: read without a lock through rrdmetric_uuid_id()
    uuidmap_free(__atomic_exchange_n(&rm->uuid, 0, __ATOMIC_RELAXED));
    rm->first_time_s = 0;
    rm->last_time_s = 0;
}

// The chart of an instance changed context: the metrics whose dimensions are not collected any more go with it, as
// they do on a restart, when they are loaded with their chart.
void rrdmetrics_move_archived(RRDINSTANCE *ri_old, RRDINSTANCE *ri_new) {
    RRDMETRIC *rm_old;
    dfe_start_reentrant(ri_old->rrdmetrics, rm_old) {
        // a metric the new instance has is not replaced: a dimension may be linked to it, or it has its own samples
        RRDMETRIC_ACQUIRED *rma = (RRDMETRIC_ACQUIRED *)dictionary_get_and_acquire_item(ri_new->rrdmetrics, string2str(rm_old->id));
        if(rma) {
            bool in_use = rrdmetric_uuid_id(rrdmetric_acquired_value(rma)) != 0;
            rrdmetric_release(rma);
            if(in_use) continue;
        }

        spinlock_lock(&ri_old->spinlock);
        if(!rm_old->uuid || rrdmetric_rrddim_atomic_load(rm_old)) {
            spinlock_unlock(&ri_old->spinlock);
            continue;
        }

        RRDMETRIC trm = {
            .uuid = uuidmap_dup(rm_old->uuid),
            .id = string_dup(rm_old->id),
            .name = string_dup(rm_old->name),
            .flags = RRD_FLAG_ARCHIVED | rrd_flag_check(rm_old, RRD_FLAG_HIDDEN), // no need for atomics
            .algorithm = rrdmetric_algorithm_atomic_load(rm_old),
            .first_time_s = rm_old->first_time_s,
            .last_time_s = rm_old->last_time_s,
        };
        rrdmetric_give_uuid_away(rm_old);
        spinlock_unlock(&ri_old->spinlock);

        if(!dictionary_set(ri_new->rrdmetrics, string2str(trm.id), &trm, sizeof(trm))) {
            // the metrics dictionary is being destroyed: free what we duplicated above (see rrdmetric_from_rrddim())
            string_freez(trm.id);
            string_freez(trm.name);
            uuidmap_free(trm.uuid);
        }
    }
    dfe_done(rm_old);
}

static const char *rrdset_receiver_replication_state(RRDSET_FLAGS flags) {
    if(flags & RRDSET_FLAG_RECEIVER_REPLICATION_FINISHED)
        return "finished";

    if(flags & RRDSET_FLAG_RECEIVER_REPLICATION_IN_PROGRESS)
        return "in progress";

    return "none";
}

// The dimension is linked to a metric that another dimension, or none, owns. The mechanism is not known, so the
// fatal reports who owns the metric now and the state of the charts involved. Only this fatal path runs it.
// - No dictionary lookups: a dimension conflict callback runs under the dimension index write lock and reaches
//   this check (rrddim_set_algorithm()).
// - The owner is read only under the instance lock, which rrdmetric_rrddim_is_freed() takes to unlink it before
//   the dimension is freed. The owner's chart flags are read only when the instance links that chart, since
//   chart teardown unlinks it under the same lock before freeing it.
// - trylock: a fatal must not wait on a lock.
// The caller's function and line are recorded, so the crash is attributed as before.
static NEVER_INLINE_COLD NORETURN void rrdmetric_not_linked_fatal(
    RRDMETRIC *rm, RRDDIM *rd, RRDDIM *seen, const char *function,
    const char *caller, unsigned long line) {

    RRDSET *st = rd->rrdset;
    RRDINSTANCE *ri = rm->ri;

    const char *owner_is = "unknown (instance lock busy)";
    bool owner_st_flags_known = false;
    RRDSET_FLAGS owner_st_flags = 0;
    int instance_linked_to_chart = -1;

    if(spinlock_trylock(&ri->spinlock)) {
        RRDDIM *owner = rrdmetric_rrddim_atomic_load(rm);
        RRDSET *ri_st = rrdinstance_rrdset_atomic_load(ri);
        instance_linked_to_chart = (ri_st == st);

        if(!owner)
            owner_is = "none";
        else if(owner == rd)
            owner_is = "this dimension";
        else if(owner->rrdset == st)
            owner_is = "another dimension of this chart";
        else {
            owner_is = "a dimension of another chart";
            if(owner->rrdset && ri_st == owner->rrdset) {
                owner_st_flags = rrdset_flag_get(owner->rrdset);
                owner_st_flags_known = true;
            }
        }

        spinlock_unlock(&ri->spinlock);
    }

    RRDSET_FLAGS st_flags = rrdset_flag_get(st);

    char owner_chart[96] = "";
    if(owner_st_flags_known)
        snprintfz(owner_chart, sizeof(owner_chart),
                  " (obsolete %d, indexed %d, delete committed %d, replication %s)",
                  (owner_st_flags & RRDSET_FLAG_OBSOLETE) ? 1 : 0,
                  (owner_st_flags & RRDSET_FLAG_INDEXED_ID) ? 1 : 0,
                  (owner_st_flags & RRDSET_FLAG_DELETE_COMMITTED) ? 1 : 0,
                  rrdset_receiver_replication_state(owner_st_flags));

    // The status file keeps 511 bytes of the message: the ids are capped and the chart id goes last,
    // so the diagnostics always fit.
    netdata_logger_fatal(
        __FILE__, caller, line,
        "RRDMETRIC: '%.64s' is not linked to RRDDIM '%.64s' at %s(); "
        "check saw %s, owner now %s%s; dimension obsolete %d; "
        "chart obsolete %d, indexed %d, delete committed %d, replication %s, owns the instance %d; "
        "chart '%.128s'",
        string2str(rm->id), rrddim_id(rd), function,
        seen ? "another dimension" : "none", owner_is, owner_chart,
        rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE) ? 1 : 0,
        (st_flags & RRDSET_FLAG_OBSOLETE) ? 1 : 0,
        (st_flags & RRDSET_FLAG_INDEXED_ID) ? 1 : 0,
        (st_flags & RRDSET_FLAG_DELETE_COMMITTED) ? 1 : 0,
        rrdset_receiver_replication_state(st_flags),
        instance_linked_to_chart,
        rrdset_id(st));
}

#define rrddim_get_rrdmetric(rd) rrddim_get_rrdmetric_with_trace(rd, __FUNCTION__)
static ALWAYS_INLINE RRDMETRIC *rrddim_get_rrdmetric_with_trace(RRDDIM *rd, const char *function) {
    if(unlikely(!rd->rrdcontexts.rrdmetric)) {
        netdata_log_error("RRDMETRIC: RRDDIM '%s' is not linked to an RRDMETRIC at %s()", rrddim_id(rd), function);
        return NULL;
    }

    RRDMETRIC *rm = rrdmetric_acquired_value(rd->rrdcontexts.rrdmetric);
    if(unlikely(!rm)) {
        netdata_log_error("RRDMETRIC: RRDDIM '%s' lost the link to its RRDMETRIC at %s()", rrddim_id(rd), function);
        return NULL;
    }

    RRDDIM *owner = rrdmetric_rrddim_atomic_load(rm);
    if(unlikely(owner != rd))
        rrdmetric_not_linked_fatal(rm, rd, owner, function, __FUNCTION__, __LINE__);

    return rm;
}

inline void rrdmetric_rrddim_is_freed(RRDDIM *rd) {
    if(unlikely(!rd->rrdcontexts.rrdmetric)) {
        netdata_log_error("RRDMETRIC: RRDDIM '%s' is not linked to an RRDMETRIC at %s()", rrddim_id(rd), __FUNCTION__);
        return;
    }

    RRDMETRIC *rm = rrdmetric_acquired_value(rd->rrdcontexts.rrdmetric);
    if(unlikely(!rm)) {
        netdata_log_error("RRDMETRIC: RRDDIM '%s' lost the link to its RRDMETRIC at %s()", rrddim_id(rd), __FUNCTION__);
        return;
    }

    // A dimension of a chart re-created with the same id may have taken the metric over
    // (rrdmetric_conflict_callback()). Then the metric is not ours to archive: only release our reference.
    spinlock_lock(&rm->ri->spinlock);
    bool owned = rrdmetric_rrddim_atomic_load(rm) == rd;
    if(owned) {
        if(unlikely(rrd_flag_is_collected(rm)))
            rrdmetric_set_archived(rm);

        rrdmetric_rrddim_atomic_store(rm, NULL);
    }
    spinlock_unlock(&rm->ri->spinlock);

    if(owned)
        rrdmetric_trigger_updates(rm);
    rrdmetric_release(rd->rrdcontexts.rrdmetric);
    rd->rrdcontexts.rrdmetric = NULL;
    rrdmetric_not_collected_rrddim(rd);
}

inline void rrdmetric_updated_rrddim_flags(RRDDIM *rd) {
    rrdmetric_not_collected_rrddim(rd);

    RRDMETRIC *rm = rrddim_get_rrdmetric(rd);
    if(unlikely(!rm)) return;

    if(unlikely(rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE))) {
        if(unlikely(rrd_flag_is_collected(rm)))
            rrdmetric_set_archived(rm);
    }

    rrdmetric_trigger_updates(rm);
}

inline void rrdmetric_updated_rrddim_algorithm(RRDDIM *rd) {
    rrdmetric_not_collected_rrddim(rd);

    RRDMETRIC *rm = rrddim_get_rrdmetric(rd);
    if(unlikely(!rm)) return;

    // a dimension re-created with the same id may take the metric over after the check above
    // (rrdmetric_conflict_callback()): then the algorithm is not ours to set
    spinlock_lock(&rm->ri->spinlock);
    if(rrdmetric_rrddim_atomic_load(rm) == rd && rrdmetric_algorithm_atomic_load(rm) != rd->algorithm) {
        rrdmetric_algorithm_atomic_store(rm, rd->algorithm);
        rrd_flag_set_updated(rm, RRD_FLAG_UPDATE_REASON_CHANGED_METADATA);
    }
    spinlock_unlock(&rm->ri->spinlock);

    rrdmetric_trigger_updates(rm);
}

ALWAYS_INLINE void rrdmetric_collected_rrddim(RRDDIM *rd) {
    if(rd->rrdcontexts.collected)
        return;

    rd->rrdcontexts.collected = true;

    RRDMETRIC *rm = rrddim_get_rrdmetric(rd);
    if(unlikely(!rm)) return;

    if(unlikely(!rrd_flag_is_collected(rm)))
        rrdmetric_set_collected(rm);

    // we use this variable to detect BEGIN/END without SET
    rm->ri->internal.collected_metrics_count++;

    rrdmetric_trigger_updates(rm);
}
