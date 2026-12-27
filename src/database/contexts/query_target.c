// SPDX-License-Identifier: GPL-3.0-or-later

#include "rrdcontext-internal.h"
#include "database/pattern-array.h"
#include "web/api/queries/query-memory-budget.h"

#define QUERY_TARGET_MAX_REALLOC_INCREASE 500

// how much of a released QUERY_TARGET's arrays the pool may keep hot (see
// query_target_release()); anything above this is freed rather than pooled
#define QUERY_TARGET_POOL_MAX_RETAINED_BYTES (128ULL * 1024)
#define query_target_realloc_size(size, start) \
            (size) ? ((size) < QUERY_TARGET_MAX_REALLOC_INCREASE ? (size) * 2 : (size) + QUERY_TARGET_MAX_REALLOC_INCREASE) : (start)

// ----------------------------------------------------------------------------
// bounding the QUERY_TARGET while it is being built
//
// The five QUERY_TARGET arrays grow with fatal-on-failure reallocz(), and they are
// built BEFORE the query's size is known - so query_memory_admit() cannot protect
// them. A request matching millions of metrics would otherwise exhaust memory before
// admission was ever reached.
//
// Every growth is therefore checked against the size it WILL request, not the size the
// array currently holds. Checking the current size would let each array cross its
// limit by a full growth increment before anything noticed.
//
// When a growth is refused the walk stops adding items and marks the target.
// rrd2rrdr() then refuses the whole query, so a truncated target is never used to
// produce a result - a partial answer would be worse than an error.

// Aggregated in uint64_t, not size_t: each array is bounded by what reallocz() could
// actually allocate, but on a 32-bit build the SUM of the five can still exceed
// SIZE_MAX. A wrap here would understate the target and bypass the per-query cap, and
// would then release the wrong amount back to the budget.
uint64_t query_target_memory_bytes(QUERY_TARGET *qt) {
    return (uint64_t)qt->query.size * sizeof(*qt->query.array) +
           (uint64_t)qt->dimensions.size * sizeof(*qt->dimensions.array) +
           (uint64_t)qt->instances.size * sizeof(*qt->instances.array) +
           (uint64_t)qt->contexts.size * sizeof(*qt->contexts.array) +
           (uint64_t)qt->nodes.size * sizeof(*qt->nodes.array);
}

// Marks the target as unaffordable and logs why. Always returns false, so callers can
// write `return query_target_growth_refused(qt, ...)`.
static bool query_target_growth_refused(QUERY_TARGET *qt, uint64_t needed_bytes,
                                        uint64_t limit_bytes, const char *why) {
    nd_log_limit_static_global_var(erl, 10, 0);

    // keep the first reason the build stopped for, and count the query once
    if(!qt->internal.cancelled) {
        qt->internal.cancelled = QUERY_TARGET_CANCEL_OUT_OF_MEMORY;
        query_memory_count_rejection();
    }

    // note: size_snprintf() renders 0 as "off", which is nonsense in a byte count, so the
    // limit clause is only emitted when there is a meaningful number to report (the
    // free-RAM floor reports 0 when no headroom is left at all).
    char buf_needed[64], buf_limit[64];
    size_snprintf(buf_needed, sizeof(buf_needed), needed_bytes, "B", false);

    if(limit_bytes) {
        size_snprintf(buf_limit, sizeof(buf_limit), limit_bytes, "B", false);
        nd_log_limit(&erl, NDLS_DAEMON, NDLP_WARNING,
                     "QUERY '%s' REJECTED WHILE BEING PREPARED: listing the metrics to query needs "
                     "%s, which %s - the limit is %s. Reduce the scope of the request, or raise "
                     "that setting.",
                     qt->id, buf_needed, why ? why : "exceeds the query memory budget", buf_limit);
    }
    else
        nd_log_limit(&erl, NDLS_DAEMON, NDLP_WARNING,
                     "QUERY '%s' REJECTED WHILE BEING PREPARED: listing the metrics to query needs "
                     "%s, which %s. Reduce the scope of the request, or raise that setting.",
                     qt->id, buf_needed, why ? why : "exceeds the query memory budget");

    return false;
}

static bool query_target_may_grow(QUERY_TARGET *qt, uint64_t additional_bytes) {
    if(unlikely(qt->internal.cancelled))
        return false;

    const uint64_t current = query_target_memory_bytes(qt);
    const char *reason = NULL;
    uint64_t limit = 0;

    if(likely(query_memory_target_reserve(current + additional_bytes, additional_bytes,
                                          query_memory_is_essential(qt), &reason, &limit)))
        return true;

    return query_target_growth_refused(qt, current + additional_bytes, limit, reason);
}

// Ensure there is room for one more element in a QUERY_TARGET array.
//
// Returns the array to use - unchanged when no growth was needed, reallocated when it
// grew - or NULL when the growth was refused. On refusal the caller MUST NOT add the
// element; qt->internal.cancelled has been set.
static void *query_target_array_grow(QUERY_TARGET *qt, void *array, uint32_t used, uint32_t *size,
                                     size_t element_size, uint32_t start) {
    if(likely(used < *size))
        return array;

    const size_t old_mem = (size_t)*size * element_size;
    const uint32_t new_size = query_target_realloc_size(*size, start);
    const size_t new_mem = (size_t)new_size * element_size;

    // query_target_realloc_size() is uint32_t arithmetic and new_mem is a size_t
    // multiplication - neither is checked. Reaching a wrap needs the budget disabled
    // and an absurd element count (or a 32-bit build), but a wrap here would make
    // new_mem smaller than the array's logical size and turn later writes into
    // out-of-bounds writes. Refuse instead of trusting the limits to be configured.
    if(unlikely(new_size <= *size || new_mem / element_size != (size_t)new_size)) {
        query_target_growth_refused(qt, old_mem, 0, "cannot be represented");
        return NULL;
    }

    if(unlikely(!query_target_may_grow(qt, new_mem - old_mem)))
        return NULL;

    array = reallocz(array, new_mem);
    *size = new_size;

    // the separate telemetry counter, released again in query_target_free_arrays()
    __atomic_add_fetch(&netdata_buffers_statistics.query_targets_size, new_mem - old_mem, __ATOMIC_RELAXED);

    return array;
}

#define query_target_grow(qt, member, start)                                            \
    query_target_array_grow((qt), (qt)->member.array, (qt)->member.used,                \
                            &(qt)->member.size, sizeof(*(qt)->member.array), (start))

static void query_metric_release(QUERY_TARGET *qt, QUERY_METRIC *qm);
static void query_dimension_release(QUERY_DIMENSION *qd);
static void query_instance_release(QUERY_INSTANCE *qi);
static void query_context_release(QUERY_CONTEXT *qc);
static void query_node_release(QUERY_NODE *qn);

static __thread QUERY_TARGET *thread_qt = NULL;
static struct {
    struct {
        SPINLOCK spinlock;
        size_t count;
        QUERY_TARGET *base;
    } available;

    struct {
        SPINLOCK spinlock;
        size_t count;
        QUERY_TARGET *base;
    } used;
} query_target_base = {
        .available = {
                .spinlock = SPINLOCK_INITIALIZER,
                .base = NULL,
                .count = 0,
        },
        .used = {
                .spinlock = SPINLOCK_INITIALIZER,
                .base = NULL,
                .count = 0,
        },
};

// Release the five arrays and everything they reserved. Safe to call more than once.
// Callers must have reset the corresponding `used` counters first.
static void query_target_free_arrays(QUERY_TARGET *qt) {
    query_memory_target_released(query_target_memory_bytes(qt));

    __atomic_sub_fetch(&netdata_buffers_statistics.query_targets_size, (size_t)qt->query.size * sizeof(*qt->query.array), __ATOMIC_RELAXED);
    freez(qt->query.array);
    qt->query.array = NULL;
    qt->query.size = 0;

    __atomic_sub_fetch(&netdata_buffers_statistics.query_targets_size, (size_t)qt->dimensions.size * sizeof(*qt->dimensions.array), __ATOMIC_RELAXED);
    freez(qt->dimensions.array);
    qt->dimensions.array = NULL;
    qt->dimensions.size = 0;

    __atomic_sub_fetch(&netdata_buffers_statistics.query_targets_size, (size_t)qt->instances.size * sizeof(*qt->instances.array), __ATOMIC_RELAXED);
    freez(qt->instances.array);
    qt->instances.array = NULL;
    qt->instances.size = 0;

    __atomic_sub_fetch(&netdata_buffers_statistics.query_targets_size, (size_t)qt->contexts.size * sizeof(*qt->contexts.array), __ATOMIC_RELAXED);
    freez(qt->contexts.array);
    qt->contexts.array = NULL;
    qt->contexts.size = 0;

    __atomic_sub_fetch(&netdata_buffers_statistics.query_targets_size, (size_t)qt->nodes.size * sizeof(*qt->nodes.array), __ATOMIC_RELAXED);
    freez(qt->nodes.array);
    qt->nodes.array = NULL;
    qt->nodes.size = 0;
}

static void query_target_destroy(QUERY_TARGET *qt) {
    query_target_free_arrays(qt);
    freez(qt);
}

void query_target_release(QUERY_TARGET *qt) {
    if(unlikely(!qt)) return;

    internal_fatal(!qt->internal.used, "QUERY TARGET: qt to be released is not used");

    simple_pattern_free(qt->nodes.scope_pattern);
    qt->nodes.scope_pattern = NULL;

    simple_pattern_free(qt->nodes.pattern);
    qt->nodes.pattern = NULL;

    simple_pattern_free(qt->contexts.scope_pattern);
    qt->contexts.scope_pattern = NULL;

    simple_pattern_free(qt->contexts.pattern);
    qt->contexts.pattern = NULL;

    simple_pattern_free(qt->instances.pattern);
    qt->instances.pattern = NULL;

    simple_pattern_free(qt->instances.scope_pattern);
    qt->instances.scope_pattern = NULL;

    simple_pattern_free(qt->instances.chart_label_key_pattern);
    qt->instances.chart_label_key_pattern = NULL;

    simple_pattern_free(qt->instances.labels_pattern);
    qt->instances.labels_pattern = NULL;

    simple_pattern_free(qt->instances.scope_labels_pattern);
    qt->instances.scope_labels_pattern = NULL;

    simple_pattern_free(qt->instances.alerts_pattern);
    qt->instances.alerts_pattern = NULL;

    pattern_array_free(qt->instances.labels_pa);
    qt->instances.labels_pa = NULL;

    pattern_array_free(qt->instances.scope_labels_pa);
    qt->instances.scope_labels_pa = NULL;

    simple_pattern_free(qt->query.pattern);
    qt->query.pattern = NULL;
    
    simple_pattern_free(qt->dimensions.scope_pattern);
    qt->dimensions.scope_pattern = NULL;

    // release the query
    for(size_t i = 0, used = qt->query.used; i < used ;i++) {
        QUERY_METRIC *qm = query_metric(qt, i);
        query_metric_release(qt, qm);
    }
    qt->query.used = 0;

    // release the dimensions
    for(size_t i = 0, used = qt->dimensions.used; i < used ; i++) {
        QUERY_DIMENSION *qd = query_dimension(qt, i);
        query_dimension_release(qd);
    }
    qt->dimensions.used = 0;

    // release the instances
    for(size_t i = 0, used = qt->instances.used; i < used ;i++) {
        QUERY_INSTANCE *qi = query_instance(qt, i);
        query_instance_release(qi);
    }
    qt->instances.used = 0;

    // release the contexts
    for(size_t i = 0, used = qt->contexts.used; i < used ;i++) {
        QUERY_CONTEXT *qc = query_context(qt, i);
        query_context_release(qc);
    }
    qt->contexts.used = 0;

    // release the nodes
    for(size_t i = 0, used = qt->nodes.used; i < used ; i++) {
        QUERY_NODE *qn = query_node(qt, i);
        query_node_release(qn);
    }
    qt->nodes.used = 0;

    qt->db.minimum_latest_update_every_s = 0;
    qt->db.first_time_s = 0;
    qt->db.last_time_s = 0;

    for(size_t g = 0; g < MAX_QUERY_GROUP_BY_PASSES ;g++)
        qt->group_by[g].used = 0;

    qt->id[0] = '\0';

    spinlock_lock(&query_target_base.used.spinlock);
    DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(query_target_base.used.base, qt, internal.prev, internal.next);
    query_target_base.used.count--;
    spinlock_unlock(&query_target_base.used.spinlock);

    qt->internal.used = false;
    thread_qt = NULL;

    // The pool keeps a released QUERY_TARGET hot so the next query does not have to
    // grow its arrays again - but those arrays stay allocated, and stay reserved
    // against the query memory budget, for as long as the target sits in the pool.
    // A burst of very wide queries would otherwise leave the budget permanently
    // consumed by idle pool entries and get every later query rejected. So a target
    // that grew large gives its arrays back instead of hoarding them; only modest
    // ones are worth keeping hot.
    //
    // A target the budget refused gives its arrays back too, whatever their size:
    // with a small configured budget, even modest pooled arrays can be enough to
    // get the next small query refused.
    if(qt->internal.cancelled == QUERY_TARGET_CANCEL_OUT_OF_MEMORY ||
       query_target_memory_bytes(qt) > QUERY_TARGET_POOL_MAX_RETAINED_BYTES)
        query_target_free_arrays(qt);

    if (qt->internal.queries > 1000) {
        query_target_destroy(qt);
    }
    else {
        spinlock_lock(&query_target_base.available.spinlock);
        DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(query_target_base.available.base, qt, internal.prev, internal.next);
        query_target_base.available.count++;
        spinlock_unlock(&query_target_base.available.spinlock);
    }
}

static QUERY_TARGET *query_target_get(void) {
    spinlock_lock(&query_target_base.available.spinlock);
    QUERY_TARGET *qt = query_target_base.available.base;
    if (qt) {
        DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(query_target_base.available.base, qt, internal.prev, internal.next);
        query_target_base.available.count--;
    }
    spinlock_unlock(&query_target_base.available.spinlock);

    if(unlikely(!qt))
        qt = callocz(1, sizeof(*qt));

    spinlock_lock(&query_target_base.used.spinlock);
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(query_target_base.used.base, qt, internal.prev, internal.next);
    query_target_base.used.count++;
    spinlock_unlock(&query_target_base.used.spinlock);

    qt->internal.used = true;
    qt->internal.cancelled = QUERY_TARGET_CANCEL_NONE;
    qt->internal.admission = NULL;
    qt->internal.queries++;
    thread_qt = qt;

    return qt;
}

// this is used to release a query target from a cancelled thread
void query_target_free(void) {
    query_target_release(thread_qt);
}

// ----------------------------------------------------------------------------
// query API

typedef struct query_target_locals {
    time_t start_s;

    QUERY_TARGET *qt;

    RRDSET *st;

    const char *scope_nodes;
    const char *scope_contexts;
    const char *scope_instances;
    const char *scope_labels;
    const char *scope_dimensions;

    const char *nodes;
    const char *contexts;
    const char *instances;
    const char *dimensions;
    const char *chart_label_key;
    const char *labels;
    const char *alerts;

    long long after;
    long long before;
    bool match_ids;
    bool match_names;
    size_t instances_version;

    size_t metrics_skipped_due_to_not_matching_timeframe;
    size_t cancel_checks;

    char host_node_id_str[UUID_STR_LEN];
    const STRING *host_hostname; // borrowed while query_node_add() traverses one host
    QUERY_NODE *qn; // temp to pass on callbacks, ignore otherwise - no need to free
} QUERY_TARGET_LOCALS;

// how many walk steps between two timeout/interrupt checks
#define QUERY_TARGET_CANCEL_CHECK_EVERY 64

// True when building the target has to stop: its timeout expired or the requester went away.
// Without force, the clock and the interrupt callback are consulted only every
// QUERY_TARGET_CANCEL_CHECK_EVERY calls; the decision sticks once made.
static bool query_target_build_cancelled(QUERY_TARGET_LOCALS *qtl, bool force) {
    QUERY_TARGET *qt = qtl->qt;

    if(unlikely(qt->internal.cancelled))
        return true;

    if(!force && (++qtl->cancel_checks % QUERY_TARGET_CANCEL_CHECK_EVERY))
        return false;

    if(qt->request.timeout_ms > 0) {
        usec_t elapsed_ut = now_monotonic_usec() - qt->timings.received_ut;
        if(elapsed_ut >= (usec_t)qt->request.timeout_ms * USEC_PER_MS) {
            qt->internal.cancelled = QUERY_TARGET_CANCEL_TIMEOUT;
            nd_log(NDLS_ACCESS, NDLP_WARNING,
                   "QUERY CANCELED WHILE PREPARING: RUNTIME EXCEEDED %0.2f ms (LIMIT %lld ms)",
                   (NETDATA_DOUBLE)elapsed_ut / USEC_PER_MS, (long long)qt->request.timeout_ms);
            return true;
        }
    }

    if(qt->request.interrupt_callback && qt->request.interrupt_callback(qt->request.interrupt_callback_data)) {
        qt->internal.cancelled = QUERY_TARGET_CANCEL_INTERRUPTED;
        nd_log(NDLS_ACCESS, NDLP_NOTICE, "QUERY INTERRUPTED WHILE PREPARING");
        return true;
    }

    return false;
}

struct storage *query_metric_storage_engine(QUERY_TARGET *qt, QUERY_METRIC *qm, size_t tier) {
    QUERY_NODE *qn = query_node(qt, qm->link.query_node_id);
    return qn->rrdhost->db[tier].eng;
}

static inline void query_metric_release(QUERY_TARGET *qt, QUERY_METRIC *qm) {
    qm->plan.used = 0;

    // reset the tiers
    for(size_t tier = 0; tier < nd_profile.storage_tiers;tier++) {
        if(qm->tiers[tier].smh) {
            STORAGE_ENGINE *eng = query_metric_storage_engine(qt, qm, tier);
            eng->api.metric_release(qm->tiers[tier].smh);
            qm->tiers[tier].smh = NULL;
        }
    }
}

static bool query_metric_add(QUERY_TARGET_LOCALS *qtl, QUERY_NODE *qn, QUERY_CONTEXT *qc,
                             QUERY_INSTANCE *qi, size_t qd_slot, RRDMETRIC *rm, RRDR_DIMENSION_FLAGS options) {
    QUERY_TARGET *qt = qtl->qt;
    RRDINSTANCE *ri = rm->ri;

    time_t common_first_time_s = 0;
    time_t common_last_time_s = 0;
    time_t common_update_every_s = 0;
    size_t tiers_added = 0;

    struct {
        STORAGE_ENGINE *eng;
        STORAGE_METRIC_HANDLE *smh;
        time_t db_first_time_s;
        time_t db_last_time_s;
        time_t db_update_every_s;
    } tier_retention[nd_profile.storage_tiers];

    RRDDIM *rd = rrdmetric_rrddim_get_and_lock(rm);
    bool values_stored_as_rates = rrdmetric_algorithm_atomic_load(rm) == RRD_ALGORITHM_INCREMENTAL;
    UUIDMAP_ID uuid_id = rrdmetric_uuid_id(rm); // one uuid for all tiers

retry_with_current_uuid:
    for (size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
        STORAGE_ENGINE *eng = qn->rrdhost->db[tier].eng;
        tier_retention[tier].eng = eng;
        tier_retention[tier].db_update_every_s = (time_t)MIN((int64_t)qn->rrdhost->db[tier].tier_grouping * (int64_t)ri->update_every_s, (int64_t)INT32_MAX);

        if(rd && rd->tiers[tier].smh)
            tier_retention[tier].smh = eng->api.metric_dup(rd->tiers[tier].smh);
        else
            tier_retention[tier].smh = eng->api.metric_get_by_id(qn->rrdhost->db[tier].si, uuid_id);

        if(tier_retention[tier].smh) {
            tier_retention[tier].db_first_time_s = storage_engine_oldest_time_s(tier_retention[tier].eng->seb, tier_retention[tier].smh);
            tier_retention[tier].db_last_time_s = storage_engine_latest_time_s(tier_retention[tier].eng->seb, tier_retention[tier].smh);

            if(!common_first_time_s)
                common_first_time_s = tier_retention[tier].db_first_time_s;
            else if(tier_retention[tier].db_first_time_s)
                common_first_time_s = MIN(common_first_time_s, tier_retention[tier].db_first_time_s);

            if(!common_last_time_s)
                common_last_time_s = tier_retention[tier].db_last_time_s;
            else
                common_last_time_s = MAX(common_last_time_s, tier_retention[tier].db_last_time_s);

            if(!common_update_every_s)
                common_update_every_s = tier_retention[tier].db_update_every_s;
            else if(tier_retention[tier].db_update_every_s)
                common_update_every_s = MIN(common_update_every_s, tier_retention[tier].db_update_every_s);

            tiers_added++;
        }
        else {
            tier_retention[tier].db_first_time_s = 0;
            tier_retention[tier].db_last_time_s = 0;
            tier_retention[tier].db_update_every_s = 0;
        }
    }

    // a uuid swap can make the snapshot stale before any tier is found: retry with the current uuid
    // (a pass that found no tier holds no handle, so there is nothing to release)
    if(!tiers_added) {
        UUIDMAP_ID current_uuid_id = rrdmetric_uuid_id(rm);
        if(current_uuid_id != uuid_id) {
            uuid_id = current_uuid_id;
            goto retry_with_current_uuid;
        }
    }

    rrdmetric_rrddim_unlock(rd);

    for (size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
        if(!qt->db.tiers[tier].update_every || (tier_retention[tier].db_update_every_s && tier_retention[tier].db_update_every_s < qt->db.tiers[tier].update_every))
            qt->db.tiers[tier].update_every = tier_retention[tier].db_update_every_s;

        if(!qt->db.tiers[tier].retention.first_time_s || (tier_retention[tier].db_first_time_s && tier_retention[tier].db_first_time_s < qt->db.tiers[tier].retention.first_time_s))
            qt->db.tiers[tier].retention.first_time_s = tier_retention[tier].db_first_time_s;

        if(!qt->db.tiers[tier].retention.last_time_s || (tier_retention[tier].db_last_time_s && tier_retention[tier].db_last_time_s > qt->db.tiers[tier].retention.last_time_s))
            qt->db.tiers[tier].retention.last_time_s = tier_retention[tier].db_last_time_s;
    }

    bool timeframe_matches =
            (tiers_added &&
             query_matches_retention(qt->window.after, qt->window.before, common_first_time_s, common_last_time_s, common_update_every_s))
            ? true : false;

    if(timeframe_matches) {
        if(qt->request.version >= 2) {
            RRDSET *st = query_instance_rrdset(qi);
            if(st)
                rrdset_set_last_accessed_time_s(st, qtl->start_s);
        }
        else {
            // v1 queries do not keep the chart for their whole life
            RRDSET_ACQUIRED *rsa = rrdinstance_rrdset_acquire(qi->ria);
            if(rsa) {
                rrdset_set_last_accessed_time_s(rrdset_acquired_to_rrdset(rsa), qtl->start_s);
                rrdset_acquired_release(rsa);
            }
        }

        void *grown = query_target_grow(qt, query, 4);
        if(unlikely(!grown))
            // out of budget - fall through to release the tier handles we acquired
            goto cleanup;
        qt->query.array = grown;

        QUERY_METRIC *qm = &qt->query.array[qt->query.used++];
        memset(qm, 0, sizeof(*qm));

        qm->status = options;
        qm->values_stored_as_rates = values_stored_as_rates;

        // carried on the dimension flags so it survives group-by: the units
        // a result dimension deserves depend on whether EVERY metric behind
        // it was integrated from a rate into a volume
        if(!values_stored_as_rates)
            qm->status |= RRDR_DIMENSION_NOT_RATE;

        qm->link.query_node_id = qn->slot;
        qm->link.query_context_id = qc->slot;
        qm->link.query_instance_id = qi->slot;
        qm->link.query_dimension_id = qd_slot;

        if (!qt->db.first_time_s || common_first_time_s < qt->db.first_time_s)
            qt->db.first_time_s = common_first_time_s;

        if (!qt->db.last_time_s || common_last_time_s > qt->db.last_time_s)
            qt->db.last_time_s = common_last_time_s;

        for (size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
            internal_fatal(tier_retention[tier].eng != query_metric_storage_engine(qt, qm, tier), "QUERY TARGET: storage engine mismatch");
            qm->tiers[tier].smh = tier_retention[tier].smh;
            qm->tiers[tier].db_first_time_s = tier_retention[tier].db_first_time_s;
            qm->tiers[tier].db_last_time_s = tier_retention[tier].db_last_time_s;
            qm->tiers[tier].db_update_every_s = tier_retention[tier].db_update_every_s;
        }

        return true;
    }

cleanup:
    // cleanup anything we allocated to the retention we will not use
    for(size_t tier = 0; tier < nd_profile.storage_tiers;tier++) {
        if (tier_retention[tier].smh) {
            tier_retention[tier].eng->api.metric_release(tier_retention[tier].smh);
            tier_retention[tier].smh = NULL;
        }
    }

    return false;
}

static inline bool rrdmetric_retention_matches_query(QUERY_TARGET *qt, RRDMETRIC *rm, time_t now_s) {
    time_t first_time_s = rm->first_time_s;
    time_t last_time_s = rrd_flag_is_collected(rm) ? now_s : rm->last_time_s;
    time_t update_every_s = rm->ri->update_every_s;
    return query_matches_retention(qt->window.after, qt->window.before, first_time_s, last_time_s, update_every_s);
}

static inline void query_dimension_release(QUERY_DIMENSION *qd) {
    string_freez(qd->name);
    qd->name = NULL;
    rrdmetric_release(qd->rma);
    qd->rma = NULL;
}

static QUERY_DIMENSION *query_dimension_allocate(QUERY_TARGET *qt, RRDMETRIC_ACQUIRED *rma, STRING *name, QUERY_STATUS status, size_t priority) {
    void *grown = query_target_grow(qt, dimensions, 4);
    if(unlikely(!grown))
        return NULL;
    qt->dimensions.array = grown;

    QUERY_DIMENSION *qd = &qt->dimensions.array[qt->dimensions.used];
    memset(qd, 0, sizeof(*qd));

    qd->slot = qt->dimensions.used++;
    qd->rma = rrdmetric_acquired_dup(rma);
    qd->name = string_dup(name);
    qd->status = status;
    qd->priority = priority;

    return qd;
}

static bool query_dimension_add_named(QUERY_TARGET_LOCALS *qtl, QUERY_NODE *qn, QUERY_CONTEXT *qc, QUERY_INSTANCE *qi,
                                      RRDMETRIC_ACQUIRED *rma, STRING *name, bool queryable_instance,
                                      size_t *metrics_added, size_t priority) {
    QUERY_TARGET *qt = qtl->qt;
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);

    // Check scope_dimensions first - if it doesn't match, skip entirely
    if(qt->dimensions.scope_pattern) {
        SIMPLE_PATTERN_RESULT ret = SP_NOT_MATCHED;
        
        if(qtl->match_ids)
            ret = simple_pattern_matches_string_extract(qt->dimensions.scope_pattern, rm->id, NULL, 0);
            
        if(ret == SP_NOT_MATCHED && qtl->match_names && (name != rm->id || !qtl->match_ids))
            ret = simple_pattern_matches_string_extract(qt->dimensions.scope_pattern, name, NULL, 0);
            
        if(ret != SP_MATCHED_POSITIVE)
            return false;  // Skip this dimension entirely - not in scope
    }

    // Reserve room for this dimension UP FRONT, before query_metric_add() below can add
    // a metric that points at it. If we let query_dimension_allocate() fail at the end
    // instead, a metric would already be sitting in qt->query.array carrying the slot
    // number of a dimension that was never created. Nothing dereferences that during
    // cleanup today, but leaving a dangling index behind is not worth the risk when
    // reserving early costs nothing - after this, query_dimension_allocate() cannot fail.
    void *grown_dimensions = query_target_grow(qt, dimensions, 4);
    if(unlikely(!grown_dimensions))
        return false;
    qt->dimensions.array = grown_dimensions;

    QUERY_STATUS status = QUERY_STATUS_NONE;

    bool undo = false;
    if(!queryable_instance) {
        if(rrdmetric_retention_matches_query(qt, rm, qtl->start_s)) {
            qi->metrics.excluded++;
            qc->metrics.excluded++;
            qn->metrics.excluded++;
            status |= QUERY_STATUS_EXCLUDED;
        }
        else
            undo = true;
    }
    else {
        RRDR_DIMENSION_FLAGS options = RRDR_DIMENSION_DEFAULT;
        bool needed = false;

        if (qt->query.pattern) {
            // the user asked for specific dimensions

            SIMPLE_PATTERN_RESULT ret = SP_NOT_MATCHED;

            if(qtl->match_ids)
                ret = simple_pattern_matches_string_extract(qt->query.pattern, rm->id, NULL, 0);

            if(ret == SP_NOT_MATCHED && qtl->match_names && (name != rm->id || !qtl->match_ids))
                ret = simple_pattern_matches_string_extract(qt->query.pattern, name, NULL, 0);

            if(ret == SP_MATCHED_POSITIVE) {
                needed = true;
                options |= RRDR_DIMENSION_SELECTED | RRDR_DIMENSION_NONZERO;
            }
            else {
                // the user selection does not match this dimension
                // but, we may still need to query it

                if (query_target_needs_all_dimensions(qt)) {
                    // this is percentage calculation
                    // so, we need this dimension to calculate the percentage
                    needed = true;
                    options |= RRDR_DIMENSION_HIDDEN;
                }
                else {
                    // the user did not select this dimension
                    // and the calculation is not percentage
                    // so, no need to query it
                    ;
                }
            }
        }
        else {
            // we don't have a dimensions pattern
            // so this is a selected dimension
            // if it is not hidden
            RRDDIM *rd = rrdmetric_rrddim_get_and_lock(rm);
            bool hidden = rrd_flag_check(rm, RRD_FLAG_HIDDEN) || (rd && rrddim_option_check(rd, RRDDIM_OPTION_HIDDEN));
            rrdmetric_rrddim_unlock(rd);

            if(hidden) {
                // this is a hidden dimension
                // we don't need to query it
                status |= QUERY_STATUS_DIMENSION_HIDDEN;
                options |= RRDR_DIMENSION_HIDDEN;

                if (query_target_needs_all_dimensions(qt)) {
                    // this is percentage calculation
                    // so, we need this dimension to calculate the percentage
                    needed = true;
                }
            }
            else {
                // this is a not hidden dimension
                // and the user did not provide any selection for dimensions
                // so, we need to query it
                needed = true;
                options |= RRDR_DIMENSION_SELECTED;
            }
        }

        if (needed) {
            if(query_metric_add(qtl, qn, qc, qi, qt->dimensions.used, rm, options)) {
                (*metrics_added)++;

                qi->metrics.selected++;
                qc->metrics.selected++;
                qn->metrics.selected++;
            }
            else {
                undo = true;
                // a refused growth cancels the target: that is not a timeframe mismatch
                if(!qt->internal.cancelled)
                    qtl->metrics_skipped_due_to_not_matching_timeframe++;
            }
        }
        else if(rrdmetric_retention_matches_query(qt, rm, qtl->start_s)) {
            qi->metrics.excluded++;
            qc->metrics.excluded++;
            qn->metrics.excluded++;
            status |= QUERY_STATUS_EXCLUDED;
        }
        else
            undo = true;
    }

    if(undo)
        return false;

    if(unlikely(!query_dimension_allocate(qt, rma, name, status, priority)))
        return false;

    return true;
}

static bool query_dimension_add(QUERY_TARGET_LOCALS *qtl, QUERY_NODE *qn, QUERY_CONTEXT *qc, QUERY_INSTANCE *qi,
                                RRDMETRIC_ACQUIRED *rma, bool queryable_instance, size_t *metrics_added, size_t priority) {
    RRDMETRIC *rm = rrdmetric_acquired_value(rma);
    if(rrd_flag_is_deleted(rm))
        return false;

    STRING *name = rrdmetric_name_get(rm);
    bool added = query_dimension_add_named(qtl, qn, qc, qi, rma, name, queryable_instance, metrics_added, priority);
    rrd_name_release(name, rm->id);
    return added;
}

static inline STRING *rrdinstance_create_id_fqdn_v1(RRDINSTANCE_ACQUIRED *ria) {
    if(unlikely(!ria))
        return NULL;

    RRDINSTANCE *ri = rrdinstance_acquired_value(ria);
    return string_dup(ri->id);
}

static inline STRING *rrdinstance_create_name_fqdn_v1(QUERY_INSTANCE *qi) {
    if(unlikely(!qi->ria))
        return NULL;

    return string_dup(qi->name);
}

static inline STRING *rrdinstance_create_id_fqdn_v2(RRDINSTANCE_ACQUIRED *ria) {
    if(unlikely(!ria))
        return NULL;

    char buffer[RRD_ID_LENGTH_MAX + 1];

    RRDHOST *host = rrdinstance_acquired_rrdhost(ria);
    snprintfz(buffer, RRD_ID_LENGTH_MAX, "%s@%s", rrdinstance_acquired_id(ria), host->machine_guid);
    return string_strdupz(buffer);
}

static inline STRING *rrdinstance_create_name_fqdn_v2(QUERY_INSTANCE *qi, const STRING *host_hostname) {
    if(unlikely(!qi->ria))
        return NULL;

    char buffer[RRD_ID_LENGTH_MAX + 1];

    snprintfz(buffer, RRD_ID_LENGTH_MAX, "%s@%s", query_instance_name(qi), string2str(host_hostname));
    return string_strdupz(buffer);
}

inline STRING *query_instance_id_fqdn(QUERY_INSTANCE *qi, size_t version) {
    if(!qi->id_fqdn) {
        if (version <= 1)
            qi->id_fqdn = rrdinstance_create_id_fqdn_v1(qi->ria);
        else
            qi->id_fqdn = rrdinstance_create_id_fqdn_v2(qi->ria);
    }

    return qi->id_fqdn;
}

inline STRING *query_instance_name_fqdn(
    QUERY_INSTANCE *qi, size_t version, const STRING *host_hostname) {
    if(!qi->name_fqdn) {
        if (version <= 1)
            qi->name_fqdn = rrdinstance_create_name_fqdn_v1(qi);
        else
            qi->name_fqdn = rrdinstance_create_name_fqdn_v2(qi, host_hostname);
    }

    return qi->name_fqdn;
}

// the context's title, units and family are replaced and freed by rrdcontext_merge_with() under the context
// lock while the context is in use: readers take their own reference under the same lock
STRING *rrdcontext_acquired_units_dup(RRDCONTEXT_ACQUIRED *rca) {
    RRDCONTEXT *rc = rrdcontext_acquired_value(rca);
    rrdcontext_lock(rc);
    STRING *units = string_dup(rc->units);
    rrdcontext_unlock(rc);
    return units;
}

RRDSET_TYPE rrdcontext_acquired_chart_type(RRDCONTEXT_ACQUIRED *rca) {
    RRDCONTEXT *rc = rrdcontext_acquired_value(rca);
    return rc->chart_type;
}

RRDCONTEXT_ACQUIRED *rrdcontext_acquired_ref(RRDCONTEXT_ACQUIRED *rca) { return rrdcontext_acquired_dup(rca); }
void rrdcontext_acquired_unref(RRDCONTEXT_ACQUIRED *rca) { rrdcontext_release(rca); }
RRDINSTANCE_ACQUIRED *rrdinstance_acquired_ref(RRDINSTANCE_ACQUIRED *ria) { return rrdinstance_acquired_dup(ria); }
void rrdinstance_acquired_unref(RRDINSTANCE_ACQUIRED *ria) { rrdinstance_release(ria); }
RRDMETRIC_ACQUIRED *rrdmetric_acquired_ref(RRDMETRIC_ACQUIRED *rma) { return rrdmetric_acquired_dup(rma); }
void rrdmetric_acquired_unref(RRDMETRIC_ACQUIRED *rma) { rrdmetric_release(rma); }

static void query_target_eval_instance_rrdcalc(QUERY_TARGET_LOCALS *qtl __maybe_unused,
                                               QUERY_NODE *qn, QUERY_CONTEXT *qc, QUERY_INSTANCE *qi) {
    RRDSET *st = query_instance_rrdset(qi);
    if (st) {
        rrdset_touch_last_accessed_time_s(st);
        rw_spinlock_read_lock(&st->alerts.spinlock);
        for (RRDCALC *rc = st->alerts.base; rc; rc = rc->next) {
            RRDCALC_RUNTIME_SNAPSHOT snapshot;
            rrdcalc_runtime_snapshot_get(rc, &snapshot);
            switch(snapshot.status) {
                case RRDCALC_STATUS_CLEAR:
                    qi->alerts.clear++;
                    qc->alerts.clear++;
                    qn->alerts.clear++;
                    break;

                case RRDCALC_STATUS_WARNING:
                    qi->alerts.warning++;
                    qc->alerts.warning++;
                    qn->alerts.warning++;
                    break;

                case RRDCALC_STATUS_CRITICAL:
                    qi->alerts.critical++;
                    qc->alerts.critical++;
                    qn->alerts.critical++;
                    break;

                default:
                case RRDCALC_STATUS_UNINITIALIZED:
                case RRDCALC_STATUS_UNDEFINED:
                case RRDCALC_STATUS_REMOVED:
                    qi->alerts.other++;
                    qc->alerts.other++;
                    qn->alerts.other++;
                    break;
            }
        }
        rw_spinlock_read_unlock(&st->alerts.spinlock);
    }
}

static bool query_target_rrdset_matches_alert_pattern(RRDSET *st, SIMPLE_PATTERN *pattern) {
    BUFFER *wb = NULL;
    bool matched = false;
    rw_spinlock_read_lock(&st->alerts.spinlock);
    if (st->alerts.base) {
        for (RRDCALC *rc = st->alerts.base; rc; rc = rc->next) {
            SIMPLE_PATTERN_RESULT ret = simple_pattern_matches_string_extract(pattern, rc->config.name, NULL, 0);

            if(ret == SP_MATCHED_POSITIVE) {
                matched = true;
                break;
            }
            else if(ret == SP_MATCHED_NEGATIVE)
                break;

            if (!wb)
                wb = buffer_create(0, NULL);
            else
                buffer_flush(wb);

            buffer_fast_strcat(wb, string2str(rc->config.name), string_strlen(rc->config.name));
            buffer_fast_strcat(wb, ":", 1);
            RRDCALC_RUNTIME_SNAPSHOT snapshot;
            rrdcalc_runtime_snapshot_get(rc, &snapshot);
            buffer_strcat(wb, rrdcalc_status2string(snapshot.status));

            ret = simple_pattern_matches_buffer_extract(pattern, wb, NULL, 0);

            if(ret == SP_MATCHED_POSITIVE) {
                matched = true;
                break;
            }
            else if(ret == SP_MATCHED_NEGATIVE)
                break;
        }
    }
    rw_spinlock_read_unlock(&st->alerts.spinlock);

    buffer_free(wb);
    return matched;
}

static bool query_target_match_alert_pattern(RRDINSTANCE_ACQUIRED *ria, SIMPLE_PATTERN *pattern) {
    if(!pattern)
        return true;

    RRDSET_ACQUIRED *rsa = rrdinstance_acquired_rrdset_acquire(ria);
    RRDSET *st = rrdset_acquired_to_rrdset(rsa);
    bool matched = st && query_target_rrdset_matches_alert_pattern(st, pattern);
    rrdset_acquired_release(rsa);
    return matched;
}

// v2+ queries keep the chart of the instance until the instance is released; v1 queries do not
static bool query_instance_match_alert_pattern(QUERY_TARGET *qt, QUERY_INSTANCE *qi, SIMPLE_PATTERN *pattern) {
    if(!pattern)
        return true;

    if(qt->request.version < 2)
        return query_target_match_alert_pattern(qi->ria, pattern);

    RRDSET *st = query_instance_rrdset(qi);
    if(!st)
        return false;

    rrdset_touch_last_accessed_time_s(st);
    return query_target_rrdset_matches_alert_pattern(st, pattern);
}

static inline void query_instance_strings_free(QUERY_INSTANCE *qi) {
    string_freez(qi->name);
    qi->name = NULL;

    string_freez(qi->units);
    qi->units = NULL;

    string_freez(qi->id_fqdn);
    qi->id_fqdn = NULL;

    string_freez(qi->name_fqdn);
    qi->name_fqdn = NULL;
}

RRDLABELS *query_instance_labels(QUERY_INSTANCE *qi) {
    if(!qi->labels_acquired) {
        qi->labels = rrdinstance_labels_acquire_held(qi->ria, qi->rsa, NULL);
        qi->labels_acquired = true;
    }

    return qi->labels.labels;
}

// The labels of the instance as they are now (not the ones query_instance_labels() keeps for the query), for one use:
// release them with rrdinstance_labels_release(). Reuses the chart the query holds for the instance, or the one its
// kept labels hold: once a chart is deleted the instance cache lets it go, but the kept labels still defer the
// handover of its labels to the instance.
RRDINSTANCE_LABELS_REF query_instance_labels_acquire(QUERY_INSTANCE *qi) {
    return rrdinstance_labels_acquire_held(qi->ria, qi->rsa, qi->labels.rsa);
}

// The chart of the instance, looked up once and kept until the instance is released (re-validated on every call).
// Borrowed: do not release it; valid until the next call for the same instance. No side effects: callers that
// should keep a queried chart from being freed touch it themselves.
RRDSET *query_instance_rrdset(QUERY_INSTANCE *qi) {
    return rrdinstance_rrdset_cached(qi->ria, &qi->rsa);
}

static inline void query_instance_release(QUERY_INSTANCE *qi) {
    // before the instance: the labels may be the instance's own
    if(qi->labels_acquired) {
        rrdinstance_labels_release(&qi->labels);
        qi->labels_acquired = false;
    }

    rrdset_acquired_release(qi->rsa);
    qi->rsa = NULL;

    if(qi->ria) {
        rrdinstance_release(qi->ria);
        qi->ria = NULL;
    }

    query_instance_strings_free(qi);
}

static inline QUERY_INSTANCE *query_instance_allocate(QUERY_TARGET *qt, RRDINSTANCE_ACQUIRED *ria, size_t qn_slot) {
    void *grown = query_target_grow(qt, instances, 2);
    if(unlikely(!grown))
        return NULL;
    qt->instances.array = grown;

    QUERY_INSTANCE *qi = &qt->instances.array[qt->instances.used];
    memset(qi, 0, sizeof(*qi));

    qi->slot = qt->instances.used;
    qt->instances.used++;
    qi->ria = rrdinstance_acquired_dup(ria);

    // our own references: the instance's strings are replaced while the query runs
    RRDINSTANCE *ri = rrdinstance_acquired_value(ria);
    spinlock_lock(&ri->spinlock);
    qi->name = string_dup(ri->name);
    qi->units = string_dup(ri->units);
    spinlock_unlock(&ri->spinlock);
    qi->query_host_id = qn_slot;

    return qi;
}

// The instance name is replaced and freed while we use it.
// name: the name to match, when the caller holds a reference to it (so that matching and output use the same
// name) or holds the instance lock; ignored with lock_name.
// lock_name: match the instance's current name under the instance lock, taken here only if the id does not match
// (matching only reads the name; nothing done under the lock allocates or takes another lock).
static inline SIMPLE_PATTERN_RESULT query_instance_matches(RRDINSTANCE_ACQUIRED *ria,
                                             RRDINSTANCE *ri,
                                             STRING *name,
                                             bool lock_name,
                                             SIMPLE_PATTERN *instances_sp,
                                             bool match_ids,
                                             bool match_names,
                                             size_t version,
                                             const STRING *host_hostname,
                                             char *host_node_id_str) {
    SIMPLE_PATTERN_RESULT ret = SP_MATCHED_POSITIVE;

    if(instances_sp) {
        ret = SP_NOT_MATCHED;

        if(match_ids)
            ret = simple_pattern_matches_string_extract(instances_sp, ri->id, NULL, 0);

        bool locked = false;
        if(ret == SP_NOT_MATCHED && match_names && lock_name) {
            spinlock_lock(&ri->spinlock);
            locked = true;
            name = ri->name;
        }

        if (ret == SP_NOT_MATCHED && match_names && (name != ri->id || !match_ids))
            ret = simple_pattern_matches_string_extract(instances_sp, name, NULL, 0);

        // the fqdn forms are formatted on the stack, the same way query_instance_id_fqdn() and
        // query_instance_name_fqdn() build them, without interning; in v1 they are the id and the
        // name, already checked above
        char buffer[RRD_ID_LENGTH_MAX + 1];

        if (ret == SP_NOT_MATCHED && match_ids && version >= 2) {
            snprintfz(buffer, RRD_ID_LENGTH_MAX, "%s@%s",
                      rrdinstance_acquired_id(ria), rrdinstance_acquired_rrdhost(ria)->machine_guid);
            ret = simple_pattern_matches_extract(instances_sp, buffer, NULL, 0);
        }
        if (ret == SP_NOT_MATCHED && match_names && version >= 2) {
            snprintfz(buffer, RRD_ID_LENGTH_MAX, "%s@%s", string2str(name), string2str(host_hostname));
            ret = simple_pattern_matches_extract(instances_sp, buffer, NULL, 0);
        }

        if(locked)
            spinlock_unlock(&ri->spinlock);

        if (ret == SP_NOT_MATCHED && match_ids && host_node_id_str[0]) {
            snprintfz(buffer, RRD_ID_LENGTH_MAX, "%s@%s", rrdinstance_acquired_id(ria), host_node_id_str);
            ret = simple_pattern_matches_extract(instances_sp, buffer, NULL, 0);
        }
    }

    return ret;
}

static inline bool query_instance_matches_labels(
    RRDINSTANCE_ACQUIRED *ria,
    SIMPLE_PATTERN *chart_label_key_sp,
    struct pattern_array *labels_pa)
{
    // Without a label filter every instance matches. Do not read the labels then:
    // an archived instance loads them from SQLite on first access.
    if (!chart_label_key_sp && !labels_pa)
        return true;

    RRDINSTANCE_LABELS_REF lref = rrdinstance_acquired_labels_acquire(ria);

    // labels that cannot be read right now (the chart is going away or moving to another context) match nothing:
    // pattern_array_label_match() would accept them unchecked
    bool matched = true;
    if (!lref.labels)
        matched = false;
    else if (chart_label_key_sp && rrdlabels_match_simple_pattern_parsed(lref.labels, chart_label_key_sp, '\0', NULL) != SP_MATCHED_POSITIVE)
        matched = false;
    else if (labels_pa)
        matched = pattern_array_label_match(labels_pa, lref.labels, ':', NULL);

    rrdinstance_labels_release(&lref);
    return matched;
}

static bool query_instance_add(QUERY_TARGET_LOCALS *qtl, QUERY_NODE *qn, QUERY_CONTEXT *qc,
                               RRDINSTANCE_ACQUIRED *ria, bool queryable_instance, bool filter_instances) {
    RRDINSTANCE *ri = rrdinstance_acquired_value(ria);
    if(rrd_flag_is_deleted(ri))
        return false;

    QUERY_TARGET *qt = qtl->qt;

    QUERY_INSTANCE *qi = query_instance_allocate(qt, ria, qn->slot);
    if(unlikely(!qi))
        return false;

    if(queryable_instance && filter_instances)
        queryable_instance = (SP_MATCHED_POSITIVE == query_instance_matches(
                ria, ri, qi->name, false, qt->instances.pattern, qtl->match_ids, qtl->match_names, qtl->instances_version,
                qtl->host_hostname, qtl->host_node_id_str));

    // chart_label_key has no scope variant: the scope checks before this call already applied it
    if(queryable_instance)
        queryable_instance = query_instance_matches_labels(ria, NULL, qt->instances.labels_pa);

    if(queryable_instance) {
        if(qt->instances.alerts_pattern && !query_instance_match_alert_pattern(qt, qi, qt->instances.alerts_pattern))
            queryable_instance = false;
    }

    if(queryable_instance && qt->request.version >= 2)
        query_target_eval_instance_rrdcalc(qtl, qn, qc, qi);

    size_t dimensions_added = 0, metrics_added = 0, priority = 0;

    if(unlikely(qt->request.rma)) {
        if(query_dimension_add(qtl, qn, qc, qi, qt->request.rma, queryable_instance, &metrics_added, priority++))
            dimensions_added++;
    }
    else {
        RRDMETRIC *rm;
        dfe_start_read(ri->rrdmetrics, rm) {
            if(query_target_build_cancelled(qtl, false))
                break;

            if(query_dimension_add(qtl, qn, qc, qi, (RRDMETRIC_ACQUIRED *) rm_dfe.item,
                                   queryable_instance, &metrics_added, priority++))
                dimensions_added++;
        }
        dfe_done(rm);
    }

    if(!dimensions_added) {
        qt->instances.used--;
        query_instance_release(qi);
        return false;
    }
    else {
        if(metrics_added) {
            if(qt->db.minimum_latest_update_every_s == 0 || ri->update_every_s < qt->db.minimum_latest_update_every_s)
                qt->db.minimum_latest_update_every_s = ri->update_every_s;

            qc->instances.selected++;
            qn->instances.selected++;
        }
        else {
            qc->instances.excluded++;
            qn->instances.excluded++;
        }
    }

    return true;
}

static inline void query_context_release(QUERY_CONTEXT *qc) {
    string_freez(qc->title);
    qc->title = NULL;
    string_freez(qc->units);
    qc->units = NULL;
    rrdcontext_release(qc->rca);
    qc->rca = NULL;
}

static inline QUERY_CONTEXT *query_context_allocate(QUERY_TARGET *qt, RRDCONTEXT_ACQUIRED *rca) {
    void *grown = query_target_grow(qt, contexts, 2);
    if(unlikely(!grown))
        return NULL;
    qt->contexts.array = grown;

    QUERY_CONTEXT *qc = &qt->contexts.array[qt->contexts.used];
    memset(qc, 0, sizeof(*qc));
    qc->slot = qt->contexts.used++;
    qc->rca =  rrdcontext_acquired_dup(rca);

    // our own references: the context's strings are replaced while the query runs
    RRDCONTEXT *rc = rrdcontext_acquired_value(rca);
    rrdcontext_lock(rc);
    qc->title = string_dup(rc->title);
    qc->units = string_dup(rc->units);
    rrdcontext_unlock(rc);

    return qc;
}

static ssize_t query_scope_foreach_instance(QUERY_TARGET_LOCALS *qtl, QUERY_NODE *qn, QUERY_CONTEXT *qc,
                                           RRDCONTEXT_ACQUIRED *rca, bool queryable_context) {
    QUERY_TARGET *qt = qtl->qt;
    RRDCONTEXT *rc = rrdcontext_acquired_value(rca);
    ssize_t added = 0;

    if(unlikely(qt->request.ria)) {
        // Single instance requested
        RRDINSTANCE *ri = rrdinstance_acquired_value(qt->request.ria);
        
        // Check scope_instances
        if(qt->instances.scope_pattern) {
            SIMPLE_PATTERN_RESULT ret = query_instance_matches(qt->request.ria, ri, NULL, true,
                qt->instances.scope_pattern, qtl->match_ids, qtl->match_names,
                qtl->instances_version, qtl->host_hostname, qtl->host_node_id_str);
            if(ret != SP_MATCHED_POSITIVE)
                return 0;
        }
        
        // Check scope_labels
        if(qt->instances.scope_labels_pa || qt->instances.chart_label_key_pattern) {
            if(!query_instance_matches_labels(qt->request.ria,
                qt->instances.chart_label_key_pattern,
                qt->instances.scope_labels_pa))
                return 0;
        }
        
        if(query_instance_add(qtl, qn, qc, qt->request.ria, queryable_context, false))
            added++;
    }
    else if(unlikely(qtl->st && qtl->st->rrdcontexts.rrdcontext == rca)) {
        // Single chart requested
        RRDINSTANCE_ACQUIRED *ria = (RRDINSTANCE_ACQUIRED *)dictionary_get_and_acquire_item(
            rc->rrdinstances, string2str(qtl->st->id));
        if(unlikely(!ria))
            return 0;

        RRDINSTANCE *ri = rrdinstance_acquired_value(ria);
        
        // Check scope_instances
        if(qt->instances.scope_pattern) {
            SIMPLE_PATTERN_RESULT ret = query_instance_matches(ria, ri, NULL, true,
                qt->instances.scope_pattern, qtl->match_ids, qtl->match_names, 
                qtl->instances_version, qtl->host_hostname, qtl->host_node_id_str);
            if(ret != SP_MATCHED_POSITIVE) {
                rrdinstance_release(ria);
                return 0;
            }
        }
        
        // Check scope_labels
        if(qt->instances.scope_labels_pa || qt->instances.chart_label_key_pattern) {
            if(!query_instance_matches_labels(ria,
                qt->instances.chart_label_key_pattern,
                qt->instances.scope_labels_pa)) {
                rrdinstance_release(ria);
                return 0;
            }
        }
        
        if(query_instance_add(qtl, qn, qc, ria, queryable_context, false))
            added++;

        rrdinstance_release(ria);
    }
    else {
        // Pattern query - iterate through all instances
        RRDINSTANCE *ri;
        dfe_start_read(rc->rrdinstances, ri) {
            if(query_target_build_cancelled(qtl, false))
                break;

            if(rrd_flag_is_deleted(ri))
                continue;

            RRDINSTANCE_ACQUIRED *ria = (RRDINSTANCE_ACQUIRED *) ri_dfe.item;
            
            // Check scope_instances
            if(qt->instances.scope_pattern) {
                SIMPLE_PATTERN_RESULT ret = query_instance_matches(ria, ri, NULL, true,
                    qt->instances.scope_pattern, qtl->match_ids, qtl->match_names, 
                    qtl->instances_version, qtl->host_hostname, qtl->host_node_id_str);
                if(ret != SP_MATCHED_POSITIVE)
                    continue;
            }
            
            // Check scope_labels
            if(qt->instances.scope_labels_pa || qt->instances.chart_label_key_pattern) {
                if(!query_instance_matches_labels(ria,
                    qt->instances.chart_label_key_pattern,
                    qt->instances.scope_labels_pa))
                    continue;
            }
            
            if(query_instance_add(qtl, qn, qc, ria, queryable_context, true))
                added++;
        }
        dfe_done(ri);
    }
    
    return added;
}

static bool query_context_scan_should_stop(void *data) {
    return query_target_build_cancelled(data, false);
}

static ssize_t query_context_add(void *data, RRDCONTEXT_ACQUIRED *rca, bool queryable_context) {
    QUERY_TARGET_LOCALS *qtl = data;

    RRDCONTEXT *rc = rrdcontext_acquired_value(rca);
    if(rrd_flag_is_deleted(rc))
        return 0;

    QUERY_NODE *qn = qtl->qn;
    QUERY_TARGET *qt = qtl->qt;

    QUERY_CONTEXT *qc = query_context_allocate(qt, rca);
    if(unlikely(!qc))
        return 0;

    ssize_t added = query_scope_foreach_instance(qtl, qn, qc, rca, queryable_context);

    if(!added) {
        query_context_release(qc);
        qt->contexts.used--;
    }

    // a negative return stops query_scope_foreach_context()
    if(query_target_build_cancelled(qtl, false))
        return -1;

    return added;
}

static inline void query_node_release(QUERY_NODE *qn) {
    // last, after the contexts, instances and metrics of the query (and their chart references) are released
    if(qn->pinned)
        rrdhost_pin_release(qn->rrdhost);

    qn->pinned = false;
    qn->rrdhost = NULL;
}

static inline QUERY_NODE *query_node_allocate(QUERY_TARGET *qt, RRDHOST *host) {
    void *grown = query_target_grow(qt, nodes, 2);
    if(unlikely(!grown))
        return NULL;
    qt->nodes.array = grown;

    QUERY_NODE *qn = &qt->nodes.array[qt->nodes.used];
    memset(qn, 0, sizeof(*qn));

    qn->slot = qt->nodes.used++;
    qn->rrdhost = host;

    return qn;
}

static ssize_t query_node_add(void *data, RRDHOST *host, bool queryable_host) {
    QUERY_TARGET_LOCALS *qtl = data;
    QUERY_TARGET *qt = qtl->qt;

    // a negative return stops query_scope_foreach_host()
    if(query_target_build_cancelled(qtl, true))
        return -1;

    QUERY_NODE *qn = query_node_allocate(qt, host);
    if(unlikely(!qn))
        return 0;

    // the node id the host was matched with (empty when it had none), as its instances are matched
    memcpy(qn->node_id, qtl->host_node_id_str, sizeof(qn->node_id));

    // is the chart given valid?
    if(unlikely(qtl->st && (!qtl->st->rrdcontexts.rrdinstance || !qtl->st->rrdcontexts.rrdcontext))) {
        netdata_log_error("QUERY TARGET: RRDSET '%s' given, but it is not linked to rrdcontext structures. Linking it now.", rrdset_name(qtl->st));
        rrdinstance_from_rrdset(qtl->st);

        if(unlikely(qtl->st && (!qtl->st->rrdcontexts.rrdinstance || !qtl->st->rrdcontexts.rrdcontext))) {
            netdata_log_error("QUERY TARGET: RRDSET '%s' given, but failed to be linked to rrdcontext structures. Switching to context query.",
                              rrdset_name(qtl->st));

            if (!is_valid_sp(qtl->instances))
                qtl->instances = rrdset_name(qtl->st);

            qtl->st = NULL;
        }
    }

    qtl->qn = qn;

    RRDHOST_IDENTITY host_identity = { 0 };
    if(qtl->instances_version >= 2 && qtl->match_names &&
       (qt->instances.scope_pattern || qt->instances.pattern))
        host_identity = rrdhost_identity_acquire(host);
    qtl->host_hostname = host_identity.hostname;

    ssize_t added = 0;
    if(unlikely(qt->request.rca)) {
        if(query_context_add(qtl, qt->request.rca, true))
            added++;
    }
    else if(unlikely(qtl->st)) {
        // single chart data queries
        if(query_context_add(qtl, qtl->st->rrdcontexts.rrdcontext, true))
            added++;
    }
    else {
        // context pattern queries
        added = query_scope_foreach_context(
                host, qtl->scope_contexts,
                qt->contexts.scope_pattern, qt->contexts.pattern,
                query_context_add, queryable_host, qtl, query_context_scan_should_stop);

        if(added < 0)
            added = 0;
    }

    qtl->host_hostname = NULL;
    rrdhost_identity_release(&host_identity);
    qtl->qn = NULL;

    if(qt->internal.cancelled) {
        // keep the node: contexts added before the stop may reference it (added is not reliable here)
        return -1;
    }

    if(!added) {
        query_node_release(qn);
        qt->nodes.used--;
        return 0;
    }

    return 1;
}

// query_node_add() for query_scope_foreach_host_pinned(): a node kept for the host owns its pin until
// query_target_release() (also when the walk stops, cancelled, after the node was made)
static ssize_t query_node_add_pinned(void *data, RRDHOST *host, bool queryable_host, bool *keep_pin) {
    QUERY_TARGET *qt = ((QUERY_TARGET_LOCALS *)data)->qt;

    uint32_t node = qt->nodes.used;
    ssize_t ret = query_node_add(data, host, queryable_host);

    if(qt->nodes.used > node) {
        query_node(qt, node)->pinned = true;
        *keep_pin = true;
    }

    return ret;
}

void query_target_generate_name(QUERY_TARGET *qt) {
    char options_buffer[100 + 1];
    web_client_api_request_data_vX_options_to_string(options_buffer, 100, qt->request.options);

    char resampling_buffer[20 + 1] = "";
    if(qt->request.resampling_time > 1)
        snprintfz(resampling_buffer, 20, "/resampling:%lld", (long long)qt->request.resampling_time);

    char tier_buffer[20 + 1] = "";
    if(qt->request.options & RRDR_OPTION_SELECTED_TIER)
        snprintfz(tier_buffer, 20, "/tier:%zu", qt->request.tier);

    RRDHOST *query_name_host = NULL;
    if(qt->request.st)
        query_name_host = qt->request.st->rrdhost;
    else if(qt->request.host &&
            (qt->request.version < 2 ||
             (qt->request.rca && qt->request.ria && qt->request.rma)))
        query_name_host = qt->request.host;

    RRDHOST_IDENTITY query_name_identity = { 0 };
    if(query_name_host)
        query_name_identity = rrdhost_identity_acquire(query_name_host);

    if(qt->request.st)
        snprintfz(qt->id, MAX_QUERY_TARGET_ID_LENGTH, "chart://hosts:%s/instance:%s/dimensions:%s/after:%lld/before:%lld/points:%zu/group:%s%s/options:%s%s%s"
                , string2str(query_name_identity.hostname)
                , rrdset_name(qt->request.st)
                , (qt->request.dimensions) ? qt->request.dimensions : "*"
                , (long long)qt->request.after
                , (long long)qt->request.before
                , qt->request.points
                , time_grouping_tostring(qt->request.time_group_method)
                , qt->request.time_group_options ? qt->request.time_group_options : ""
                , options_buffer
                , resampling_buffer
                , tier_buffer
        );
    else if(qt->request.host && qt->request.rca && qt->request.ria && qt->request.rma)
        snprintfz(qt->id, MAX_QUERY_TARGET_ID_LENGTH, "metric://hosts:%s/context:%s/instance:%s/dimension:%s/after:%lld/before:%lld/points:%zu/group:%s%s/options:%s%s%s"
                , string2str(query_name_identity.hostname)
                , rrdcontext_acquired_id(qt->request.rca)
                , rrdinstance_acquired_id(qt->request.ria)
                , rrdmetric_acquired_id(qt->request.rma)
                , (long long)qt->request.after
                , (long long)qt->request.before
                , qt->request.points
                , time_grouping_tostring(qt->request.time_group_method)
                , qt->request.time_group_options ? qt->request.time_group_options : ""
                , options_buffer
                , resampling_buffer
                , tier_buffer
        );
    else if(qt->request.version >= 2)
        snprintfz(qt->id, MAX_QUERY_TARGET_ID_LENGTH, "data_v2://scope_nodes:%s/scope_contexts:%s/scope_instances:%s/scope_labels:%s/scope_dimensions:%s/nodes:%s/contexts:%s/instances:%s/labels:%s/dimensions:%s/after:%lld/before:%lld/points:%zu/time_group:%s%s/options:%s%s%s"
                , qt->request.scope_nodes ? qt->request.scope_nodes : "*"
                , qt->request.scope_contexts ? qt->request.scope_contexts : "*"
                , qt->request.scope_instances ? qt->request.scope_instances : "*"
                , qt->request.scope_labels ? qt->request.scope_labels : "*"
                , qt->request.scope_dimensions ? qt->request.scope_dimensions : "*"
                , qt->request.nodes ? qt->request.nodes : "*"
                , (qt->request.contexts) ? qt->request.contexts : "*"
                , (qt->request.instances) ? qt->request.instances : "*"
                , (qt->request.labels) ? qt->request.labels : "*"
                , (qt->request.dimensions) ? qt->request.dimensions : "*"
                , (long long)qt->request.after
                , (long long)qt->request.before
                , qt->request.points
                , time_grouping_tostring(qt->request.time_group_method)
                , qt->request.time_group_options ? qt->request.time_group_options : ""
                , options_buffer
                , resampling_buffer
                , tier_buffer
        );
    else
        snprintfz(qt->id, MAX_QUERY_TARGET_ID_LENGTH, "context://hosts:%s/contexts:%s/instances:%s/dimensions:%s/after:%lld/before:%lld/points:%zu/group:%s%s/options:%s%s%s"
                , (qt->request.host) ? string2str(query_name_identity.hostname) : ((qt->request.nodes) ? qt->request.nodes : "*")
                , (qt->request.contexts) ? qt->request.contexts : "*"
                , (qt->request.instances) ? qt->request.instances : "*"
                , (qt->request.dimensions) ? qt->request.dimensions : "*"
                , (long long)qt->request.after
                , (long long)qt->request.before
                , qt->request.points
                , time_grouping_tostring(qt->request.time_group_method)
                , qt->request.time_group_options ? qt->request.time_group_options : ""
                , options_buffer
                , resampling_buffer
                , tier_buffer
        );

    rrdhost_identity_release(&query_name_identity);

    // Sanitize the query ID - safe because qt->id is ASCII-only (from snprintfz)
    char buf[MAX_QUERY_TARGET_ID_LENGTH + 1];
    text_sanitize((unsigned char *)buf, (const unsigned char *)qt->id, sizeof(buf),
                  rrd_string_allowed_chars, true, "", NULL);
    strcpy(qt->id, buf);
}

QUERY_TARGET *query_target_create(QUERY_TARGET_REQUEST *qtr) {
    //if(!service_running(ABILITY_DATA_QUERIES))
    //    return NULL;

    QUERY_TARGET *qt = query_target_get();

    if(!qtr->received_ut)
        qtr->received_ut = now_monotonic_usec();

    qt->timings.received_ut = qtr->received_ut;

    if(qtr->nodes && !qtr->scope_nodes)
        qtr->scope_nodes = qtr->nodes;

    if(qtr->contexts && !qtr->scope_contexts)
        qtr->scope_contexts = qtr->contexts;

    // IMPORTANT: old dashboards do not know about scope_instances and scope_labels
    // so this code makes non-scope instances and labels to be used as scope.
    // Leave it commented!

    // if(qtr->instances && !qtr->scope_instances)
    //     qtr->scope_instances = qtr->instances;
    //
    // if(qtr->labels && !qtr->scope_labels)
    //     qtr->scope_labels = qtr->labels;

    memset(&qt->db, 0, sizeof(qt->db));
    qt->query_points = STORAGE_POINT_UNSET;

    // copy the request into query_thread_target
    qt->request = *qtr;
    qt->request.resampling_time = rrdr_resampling_time_normalize(qt->request.resampling_time);

    query_target_generate_name(qt);
    qt->window.after = qt->request.after;
    qt->window.before = qt->request.before;

    qt->window.options = qt->request.options;
    if(query_target_has_percentage_of_group(qt))
        qt->window.options &= ~RRDR_OPTION_PERCENTAGE;

    bool absolute_period_requested = rrdr_relative_window_to_absolute_query(
        &qt->window.after, &qt->window.before, &qt->window.now, unittest_running);
    qt->internal.relative = !absolute_period_requested;

    // prepare our local variables - we need these across all these functions
    QUERY_TARGET_LOCALS qtl = {
            .qt = qt,
            .start_s = now_realtime_sec(),
            .st = qt->request.st,
            .scope_nodes = qt->request.scope_nodes,
            .scope_contexts = qt->request.scope_contexts,
            .scope_instances = qt->request.scope_instances,
            .scope_labels = qt->request.scope_labels,
            .scope_dimensions = qt->request.scope_dimensions,
            .nodes = qt->request.nodes,
            .contexts = qt->request.contexts,
            .instances = qt->request.instances,
            .dimensions = qt->request.dimensions,
            .chart_label_key = qt->request.chart_label_key,
            .labels = qt->request.labels,
            .alerts = qt->request.alerts,
    };

    RRDHOST *host = qt->request.host;

    // prepare all the patterns
    qt->nodes.scope_pattern = string_to_simple_pattern(qtl.scope_nodes);
    qt->nodes.pattern = string_to_simple_pattern(qtl.nodes);

    qt->contexts.pattern = string_to_simple_pattern(qtl.contexts);
    qt->contexts.scope_pattern = string_to_simple_pattern(qtl.scope_contexts);

    qt->instances.pattern = string_to_simple_pattern(qtl.instances);
    qt->instances.scope_pattern = string_to_simple_pattern(qtl.scope_instances);
    qt->query.pattern = string_to_simple_pattern(qtl.dimensions);
    qt->dimensions.scope_pattern = string_to_simple_pattern(qtl.scope_dimensions);
    qt->instances.chart_label_key_pattern = string_to_simple_pattern(qtl.chart_label_key);
    qt->instances.labels_pattern = string_to_simple_pattern(qtl.labels);
    qt->instances.scope_labels_pattern = string_to_simple_pattern(qtl.scope_labels);
    qt->instances.alerts_pattern = string_to_simple_pattern(qtl.alerts);
    
    // Pre-compile pattern arrays for labels
    if(qt->instances.labels_pattern)
        qt->instances.labels_pa = pattern_array_add_simple_pattern(NULL, qt->instances.labels_pattern, ':');
    if(qt->instances.scope_labels_pattern)
        qt->instances.scope_labels_pa = pattern_array_add_simple_pattern(NULL, qt->instances.scope_labels_pattern, ':');

    qtl.match_ids = qt->request.options & RRDR_OPTION_MATCH_IDS;
    qtl.match_names = qt->request.options & RRDR_OPTION_MATCH_NAMES;
    if(likely(!qtl.match_ids && !qtl.match_names))
        qtl.match_ids = qtl.match_names = true;

    // the instance names matched may be newer than the response shape (see weights)
    qtl.instances_version = qt->request.instances_version ? qt->request.instances_version : qt->request.version;

    // verify that the chart belongs to the host we are interested
    if(qtl.st) {
        if (!host) {
            // It is NULL, set it ourselves.
            host = qtl.st->rrdhost;
        }
        else if (unlikely(host != qtl.st->rrdhost)) {
            // Oops! A different host!
            RRDHOST_IDENTITY host_identity = rrdhost_identity_acquire(host);
            RRDHOST_IDENTITY chart_host_identity = rrdhost_identity_acquire(qtl.st->rrdhost);
            netdata_log_error("QUERY TARGET: RRDSET '%s' given does not belong to host '%s'. Switching query host to '%s'",
                  rrdset_name(qtl.st), string2str(host_identity.hostname), string2str(chart_host_identity.hostname));
            rrdhost_identity_release(&chart_host_identity);
            rrdhost_identity_release(&host_identity);
            host = qtl.st->rrdhost;
        }
    }

    if(host) {
        if(!UUIDiszero(host->node_id))
            uuid_unparse_lower(host->node_id.uuid, qtl.host_node_id_str);
        else
            qtl.host_node_id_str[0] = '\0';

        // single host query
        qt->versions.contexts_hard_hash = dictionary_version(host->rrdctx.contexts);
        qt->versions.contexts_soft_hash = rrdcontext_queue_version(&host->rrdctx.hub_queue);
        qt->versions.alerts_hard_hash = dictionary_version(host->rrdcalc_root_index);
        qt->versions.alerts_soft_hash = __atomic_load_n(&host->health_transitions, __ATOMIC_RELAXED);
        query_node_add(&qtl, host, true);
    }
    else {
        // The query keeps the hosts it uses (raw pointers, and references to their contexts, instances and charts)
        // until it is released, so it pins them: a host being removed is left out, and a host the query keeps
        // cannot be removed under it.
        query_scope_foreach_host_pinned(qt->nodes.scope_pattern, qt->nodes.pattern,
                                        query_node_add_pinned, &qtl,
                                        &qt->versions,
                                        qtl.host_node_id_str);

        // no node: maybe no host was visited, so report a cancellation as visiting one would
        if(!qt->nodes.used)
            query_target_build_cancelled(&qtl, true);
    }

    // a cancelled target is incomplete: callers get it back marked, and rrd2rrdr() does not execute it
    if(unlikely(qt->internal.cancelled)) {
        qt->timings.preprocessed_ut = now_monotonic_usec();
        return qt;
    }

    // we need the available db retention for this call
    // so it has to be done last
    if(unlikely(!query_target_calculate_window(qt))) {
        query_target_release(qt);
        return NULL;
    }

    qt->timings.preprocessed_ut = now_monotonic_usec();

    return qt;
}

// true when the dimension matches the pattern (or there is no pattern) by id or by name;
// name is the metric's name, read by the caller under the instance lock it still holds (the name is replaced
// and freed while we use it), or NULL when names are not matched
static bool query_metric_name_matches(RRDMETRIC *rm, STRING *name, SIMPLE_PATTERN *sp,
                                      bool match_ids, bool match_names) {
    if(!sp)
        return true;

    SIMPLE_PATTERN_RESULT ret = SP_NOT_MATCHED;

    if (match_ids)
        ret = simple_pattern_matches_string_extract(sp, rm->id, NULL, 0);

    if (ret == SP_NOT_MATCHED && match_names && (name != rm->id || !match_ids))
        ret = simple_pattern_matches_string_extract(sp, name, NULL, 0);

    return ret == SP_MATCHED_POSITIVE;
}

ssize_t weights_foreach_rrdmetric_in_context(RRDCONTEXT_ACQUIRED *rca,
                                            SIMPLE_PATTERN *scope_instances_sp,
                                            struct pattern_array *scope_labels_pa,
                                            SIMPLE_PATTERN *scope_dimensions_sp,
                                            SIMPLE_PATTERN *instances_sp,
                                            SIMPLE_PATTERN *chart_label_key_sp,
                                            struct pattern_array *labels_pa,
                                            SIMPLE_PATTERN *alerts_sp,
                                            SIMPLE_PATTERN *dimensions_sp,
                                            bool match_ids, bool match_names,
                                            size_t version,
                                            weights_add_metric_t cb,
                                            void *data
                                           ) {
    RRDCONTEXT *rc = rrdcontext_acquired_value(rca);
    if(!rc || rrd_flag_is_deleted(rc))
        return 0;

    char host_node_id_str[UUID_STR_LEN] = "";
    if((scope_instances_sp || instances_sp) && match_ids && !UUIDiszero(rc->rrdhost->node_id))
        uuid_unparse_lower(rc->rrdhost->node_id.uuid, host_node_id_str);

    RRDHOST_IDENTITY host_identity = { 0 };
    if(version >= 2 && match_names && (scope_instances_sp || instances_sp))
        host_identity = rrdhost_identity_acquire(rc->rrdhost);

    bool proceed = true;

    ssize_t count = 0;
    RRDINSTANCE *ri;
    dfe_start_read(rc->rrdinstances, ri) {
                if(rrd_flag_is_deleted(ri))
                    continue;

                RRDINSTANCE_ACQUIRED *ria = (RRDINSTANCE_ACQUIRED *) ri_dfe.item;
                
                // scope_instances and instances match the same name, under the instance lock
                // (the name is replaced and freed while we use it; matching only reads it)
                if(scope_instances_sp || instances_sp) {
                    if(match_names)
                        spinlock_lock(&ri->spinlock);
                    STRING *name = match_names ? ri->name : NULL;
                    bool matched =
                        (!scope_instances_sp ||
                         query_instance_matches(ria, ri, name, false, scope_instances_sp, match_ids, match_names, version,
                                                host_identity.hostname, host_node_id_str) == SP_MATCHED_POSITIVE) &&
                        (!instances_sp ||
                         query_instance_matches(ria, ri, name, false, instances_sp, match_ids, match_names, version,
                                                host_identity.hostname, host_node_id_str) == SP_MATCHED_POSITIVE);
                    if(match_names)
                        spinlock_unlock(&ri->spinlock);

                    if(!matched)
                        continue;
                }

                // Check scope_labels - if it doesn't match, skip entirely
                if(scope_labels_pa) {
                    if(!query_instance_matches_labels(ria, NULL, scope_labels_pa))
                        continue;
                }

                if(!query_instance_matches_labels(ria, chart_label_key_sp, labels_pa))
                    continue;

                if(alerts_sp && !query_target_match_alert_pattern(ria, alerts_sp))
                    continue;

                dfe_unlock(ri);

                RRDMETRIC *rm;
                dfe_start_read(ri->rrdmetrics, rm) {
                            if(rrd_flag_is_deleted(rm))
                                continue;

                            RRDMETRIC_ACQUIRED *rma = (RRDMETRIC_ACQUIRED *)rm_dfe.item;

                            // scope_dimensions and dimensions match the same name, under the instance lock
                            // (the name is replaced and freed while we use it; matching only reads it)
                            if(scope_dimensions_sp || dimensions_sp) {
                                if(match_names)
                                    spinlock_lock(&rm->ri->spinlock);
                                STRING *name = match_names ? rm->name : NULL;
                                bool matched =
                                    query_metric_name_matches(rm, name, scope_dimensions_sp, match_ids, match_names) &&
                                    query_metric_name_matches(rm, name, dimensions_sp, match_ids, match_names);
                                if(match_names)
                                    spinlock_unlock(&rm->ri->spinlock);

                                if(!matched)
                                    continue;
                            }

                            dfe_unlock(rm);

                            ssize_t ret = cb(data, rc->rrdhost, rca, ria, rma);

                            if(ret < 0) {
                                proceed = false;
                                break;
                            }

                            count += ret;
                        }
                dfe_done(rm);

                if(unlikely(!proceed))
                    break;
            }
    dfe_done(ri);

    rrdhost_identity_release(&host_identity);
    return count;
}
