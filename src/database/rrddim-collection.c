// SPDX-License-Identifier: GPL-3.0-or-later

#include "rrddim-collection.h"

ALWAYS_INLINE void store_metric_collection_completed() {
    pulse_queries_rrdset_collection_completed(rrdset_done_statistics_points_stored_per_tier);
}

static inline time_t tier_next_point_time_s(RRDDIM *rd, struct rrddim_tier *t, time_t now_s) {
    time_t loop = (time_t)rd->rrdset->update_every * (time_t)t->tier_grouping;
    return now_s + loop - ((now_s + loop) % loop);
}

#define LAST_COMPLETED_POINT_EXISTS(t) (t->last_completed_point.end_time_s != 0)

ALWAYS_INLINE_HOT
void store_metric_at_tier_flush_last_completed(RRDDIM *rd __maybe_unused, size_t tier, struct rrddim_tier *t) {
    // when there is no end_time_s we do not have a saved last_completed_point
    if(!LAST_COMPLETED_POINT_EXISTS(t)) return;

    STORAGE_POINT *sp = &t->last_completed_point;
    if(likely(!storage_point_is_unset(t->last_completed_point)) || (sp->flags & SP_SOURCE_FLAGS)) {
        storage_engine_store_metric(
            t->sch,
            sp->end_time_s * USEC_PER_SEC,
            sp->sum,
            sp->min,
            sp->max,
            sp->count,
            sp->anomaly_count,
            sp->flags);
    }
    else {
        storage_engine_store_metric(
            t->sch,
            sp->end_time_s * USEC_PER_SEC,
            NAN,
            NAN,
            NAN,
            0,
            0, SN_FLAG_NONE);
    }

    rrdset_done_statistics_points_stored_per_tier[tier]++;

    // make the point unset
    storage_point_unset(t->last_completed_point);
}

ALWAYS_INLINE_HOT
static void store_metric_at_tier_save_last_completed(RRDDIM *rd, size_t tier, struct rrddim_tier *t, STORAGE_POINT sp) {
    // make sure the last_completed_point is empty
    store_metric_at_tier_flush_last_completed(rd, tier, t);

    // copy the point
    t->last_completed_point = sp;

    // set the end_time_s, so that we will know we have saved a last_completed_point
    t->last_completed_point.end_time_s = t->next_point_end_time_s;
}

ALWAYS_INLINE_HOT
void store_metric_at_tier(RRDDIM *rd, size_t tier, struct rrddim_tier *t, STORAGE_POINT sp, usec_t now_ut __maybe_unused) {
    // a tier whose update every does not fit in INT32_MAX stores nothing for this chart
    if(unlikely(!rrdset_tier_update_every_s(rd->rrdset, tier)))
        return;

    if(storage_point_has_counter_source(&sp)) {
        if(netdata_double_isnumber(sp.sum) && signbit(sp.sum))
            sp.flags |= SP_FLAG_NEGATIVE_PRESENTATION;
        storage_point_make_positive(sp);
    }

    // Slow collection can skip a flush instant; preserve the modulo phase without requiring an exact hit.
    if(LAST_COMPLETED_POINT_EXISTS(t) &&
       sp.start_time_s - sp.start_time_s % t->last_completed_point_flush_modulo > t->last_completed_point.end_time_s)
        store_metric_at_tier_flush_last_completed(rd, tier, t);

    if (unlikely(!t->next_point_end_time_s))
        t->next_point_end_time_s = tier_next_point_time_s(rd, t, sp.end_time_s);

    if(unlikely(sp.start_time_s >= t->next_point_end_time_s)) {
        // flush the virtual point, it is done

        if (likely(!storage_point_is_unset(t->virtual_point)) || (t->virtual_point.flags & SP_SOURCE_FLAGS))
            store_metric_at_tier_save_last_completed(rd, tier, t, t->virtual_point);
        else
            store_metric_at_tier_save_last_completed(rd, tier, t, STORAGE_POINT_UNSET);

        storage_point_unset(t->virtual_point);
        t->next_point_end_time_s = tier_next_point_time_s(rd, t, sp.end_time_s);
    }

    storage_point_merge_collection(&t->virtual_point, &sp);
}

NOT_INLINE_HOT
#ifdef NETDATA_LOG_COLLECTION_ERRORS
void rrddim_store_metric_with_trace(RRDDIM *rd, usec_t point_end_time_ut, NETDATA_DOUBLE n, SN_FLAGS flags, const char *function) {
#else // !NETDATA_LOG_COLLECTION_ERRORS
void rrddim_store_metric(RRDDIM *rd, usec_t point_end_time_ut, NETDATA_DOUBLE n, SN_FLAGS flags) {
#endif // !NETDATA_LOG_COLLECTION_ERRORS

    static __thread struct log_stack_entry lgs[] = {
        [0] = ND_LOG_FIELD_STR(NDF_NIDL_DIMENSION, NULL),
        [1] = ND_LOG_FIELD_END(),
    };
    lgs[0].str = rd->id;
    log_stack_push(lgs);

#ifdef NETDATA_LOG_COLLECTION_ERRORS
    rd->rrddim_store_metric_count++;

    if(likely(rd->rrddim_store_metric_count > 1)) {
        usec_t expected = rd->rrddim_store_metric_last_ut + rd->rrdset->update_every * USEC_PER_SEC;

        if(point_end_time_ut != rd->rrddim_store_metric_last_ut) {
            internal_error(true,
                           "%s COLLECTION: 'host:%s/chart:%s/dim:%s' granularity %d, collection %zu, expected to store at tier 0 a value at %llu, but it gave %llu [%s%llu usec] (called from %s(), previously by %s())",
                           (point_end_time_ut < rd->rrddim_store_metric_last_ut) ? "**PAST**" : "GAP",
                           rrdhost_hostname(rd->rrdset->rrdhost), rrdset_id(rd->rrdset), rrddim_id(rd),
                           rd->rrdset->update_every,
                           rd->rrddim_store_metric_count,
                           expected, point_end_time_ut,
                           (point_end_time_ut < rd->rrddim_store_metric_last_ut)?"by -" : "gap ",
                           expected - point_end_time_ut,
                           function,
                           rd->rrddim_store_metric_last_caller?rd->rrddim_store_metric_last_caller:"none");
        }
    }

    rd->rrddim_store_metric_last_ut = point_end_time_ut;
    rd->rrddim_store_metric_last_caller = function;
#endif // NETDATA_LOG_COLLECTION_ERRORS

    bool counter = rd->algorithm == RRD_ALGORITHM_INCREMENTAL;
    flags |= counter ? SP_FLAG_COUNTER_SOURCE : SP_FLAG_ORDINARY_SOURCE;

    // store the metric on tier 0
    storage_engine_store_metric(rd->tiers[0].sch, point_end_time_ut,
                                n, 0, 0,
                                1, 0, flags);

    rrdset_done_statistics_points_stored_per_tier[0]++;

    time_t now_s = (time_t)(point_end_time_ut / USEC_PER_SEC);

    NETDATA_DOUBLE tier_value = counter ? fabsndd(n) : n;
    if(counter && netdata_double_isnumber(n) && signbit(n))
        flags |= SP_FLAG_NEGATIVE_PRESENTATION;
    STORAGE_POINT sp = {
        .start_time_s = now_s - rd->rrdset->update_every,
        .end_time_s = now_s,
        .min = tier_value,
        .max = tier_value,
        .sum = tier_value,
        .counter = NAN,
        .count = 1,
        .anomaly_count = (flags & SN_FLAG_NOT_ANOMALOUS) ? 0 : 1,
        .flags = flags
    };

    for(size_t tier = 1; tier < nd_profile.storage_tiers;tier++) {
        if(unlikely(!rd->tiers[tier].smh)) continue;

        struct rrddim_tier *t = &rd->tiers[tier];

        if(!rrddim_option_check(rd, RRDDIM_OPTION_BACKFILLED_HIGH_TIERS)) {
            // we have not collected this tier before
            // let's fill any gap that may exist
            backfill_tier_from_smaller_tiers(rd, tier, now_s);
        }

        store_metric_at_tier(rd, tier, t, sp, point_end_time_ut);
    }
    rrddim_option_set(rd, RRDDIM_OPTION_BACKFILLED_HIGH_TIERS);

    rrdcontext_collected_rrddim(rd);
    log_stack_pop(&lgs);
}
