// SPDX-License-Identifier: GPL-3.0-or-later

#include "health.h"
#include "health_internals.h"
#include "health-alert-entry.h"
#include "health_event_loop_uv.h"

// Main-loop worker job IDs are defined in health_event_loop_uv.h;
// health_evloop_iteration is declared extern there and defined here.
uint64_t health_evloop_iteration = 0;

uint64_t health_evloop_current_iteration(void) {
    return __atomic_load_n(&health_evloop_iteration, __ATOMIC_RELAXED);
}

uint64_t rrdhost_health_evloop_last_iteration(RRDHOST *host) {
    return __atomic_load_n(&host->health.evloop_iteration, __ATOMIC_RELAXED);
}

void rrdhost_set_health_evloop_iteration(RRDHOST *host) {
    __atomic_store_n(&host->health.evloop_iteration,
                     health_evloop_current_iteration(), __ATOMIC_RELAXED);
}

static inline void health_alert_status_counts_add(struct health_alert_status_counts *c, RRDCALC_STATUS status) {
    switch(status) {
        case RRDCALC_STATUS_CLEAR:
            c->clear++;
            break;

        case RRDCALC_STATUS_WARNING:
            c->warning++;
            break;

        case RRDCALC_STATUS_CRITICAL:
            c->critical++;
            break;

        case RRDCALC_STATUS_UNDEFINED:
            c->undefined++;
            break;

        case RRDCALC_STATUS_UNINITIALIZED:
            c->uninitialized++;
            break;

        default:
            break;
    }
}

static inline void health_alert_status_counts_sub(struct health_alert_status_counts *c, RRDCALC_STATUS status) {
    switch(status) {
        case RRDCALC_STATUS_CLEAR:
            if(c->clear) c->clear--;
            break;

        case RRDCALC_STATUS_WARNING:
            if(c->warning) c->warning--;
            break;

        case RRDCALC_STATUS_CRITICAL:
            if(c->critical) c->critical--;
            break;

        case RRDCALC_STATUS_UNDEFINED:
            if(c->undefined) c->undefined--;
            break;

        case RRDCALC_STATUS_UNINITIALIZED:
            if(c->uninitialized) c->uninitialized--;
            break;

        default:
            break;
    }
}

static inline uint64_t health_alert_status_snapshot_begin_update(RRDHOST *host) {
    // Make generation odd (writer in progress) so readers can safely retry/fallback.
    uint64_t generation = __atomic_add_fetch(&host->health.alert_status_snapshot.generation, 1, __ATOMIC_ACQ_REL);
    if(!(generation & 1))
        generation = __atomic_add_fetch(&host->health.alert_status_snapshot.generation, 1, __ATOMIC_ACQ_REL);

    __atomic_store_n(&host->health.alert_status_snapshot.valid, 0, __ATOMIC_RELEASE);
    return generation;
}

static inline void health_alert_status_snapshot_finish_update(
    RRDHOST *host,
    const struct health_alert_status_counts *counts,
    uint64_t odd_generation) {

    __atomic_store_n(&host->health.alert_status_snapshot.counts.clear, counts->clear, __ATOMIC_RELAXED);
    __atomic_store_n(&host->health.alert_status_snapshot.counts.warning, counts->warning, __ATOMIC_RELAXED);
    __atomic_store_n(&host->health.alert_status_snapshot.counts.critical, counts->critical, __ATOMIC_RELAXED);
    __atomic_store_n(&host->health.alert_status_snapshot.counts.undefined, counts->undefined, __ATOMIC_RELAXED);
    __atomic_store_n(&host->health.alert_status_snapshot.counts.uninitialized, counts->uninitialized, __ATOMIC_RELAXED);

    __atomic_store_n(&host->health.alert_status_snapshot.valid, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&host->health.alert_status_snapshot.generation, odd_generation + 1, __ATOMIC_RELEASE);
}

// ----------------------------------------------------------------------------
// health main thread and friends

static inline RRDCALC_STATUS rrdcalc_value2status(NETDATA_DOUBLE n) {
    if(isnan(n) || isinf(n)) return RRDCALC_STATUS_UNDEFINED;
    if(n) return RRDCALC_STATUS_RAISED;
    return RRDCALC_STATUS_CLEAR;
}

static inline int rrdcalc_isrunnable(RRDCALC *rc, RRDSET *st, time_t now, time_t *next_run) {
    if(unlikely(!st)) {
        return 0;
    }

    if(unlikely(rc->next_update > now)) {
        if (unlikely(*next_run > rc->next_update)) {
            // update the next_run time of the main loop
            // to run this alarm precisely the time required
            *next_run = rc->next_update;
        }

        return 0;
    }

    if(unlikely(rc->config.update_every <= 0)) {
        return 0;
    }

    if(unlikely(rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE))) {
        return 0;
    }

    if(unlikely(!st->last_collected_time.tv_sec || st->counter_done < 2)) {
        return 0;
    }

    int update_every = st->update_every;
    time_t first = rrdset_first_entry_s(st);
    time_t last = rrdset_last_entry_s(st);

    if(unlikely(nd_time_t_add_compare(now, update_every, first) < 0 /* || now - update_every > last */)) {
        return 0;
    }

    if(RRDCALC_HAS_DB_LOOKUP(rc)) {
        intmax_t lookup_offset = (intmax_t)rc->config.before + (intmax_t)rc->config.after;

        if(nd_time_t_add_compare(now, lookup_offset + update_every, first) < 0 ||
           nd_time_t_add_compare(now, lookup_offset - update_every, last) > 0) {
            return 0;
        }
    }

    return 1;
}

static void health_execute_delayed_initializations(RRDHOST *host) {
    health_plugin_init();

    RRDSET *st;

    // Atomically snapshot + clear the host pending flags. A separate check-then-clear
    // would race with concurrent setters (e.g. label updaters in plugins/streaming),
    // and a flag set between check and clear would be lost.
    RRDHOST_FLAGS old_host_flags = rrdhost_flag_set_and_clear(
        host, 0,
        RRDHOST_FLAG_PENDING_HEALTH_INITIALIZATION | RRDHOST_FLAG_PENDING_LABEL_RECHECK);

    bool host_pending_init    = old_host_flags & RRDHOST_FLAG_PENDING_HEALTH_INITIALIZATION;
    bool host_pending_recheck = old_host_flags & RRDHOST_FLAG_PENDING_LABEL_RECHECK;

    if (!host_pending_init && !host_pending_recheck) return;

    rrdset_foreach_reentrant(st, host) {
        // Same race applies per-chart: snapshot + clear atomically so a concurrent
        // CLABEL stream commit or rrdset_update_rrdlabels() cannot have its
        // pending-recheck request swallowed by a separate clear.
        RRDSET_FLAGS old_st_flags = rrdset_flag_set_and_clear(
            st, 0,
            RRDSET_FLAG_PENDING_HEALTH_INITIALIZATION | RRDSET_FLAG_PENDING_LABEL_RECHECK);

        bool needs_init    = old_st_flags & RRDSET_FLAG_PENDING_HEALTH_INITIALIZATION;
        bool needs_recheck = host_pending_recheck || (old_st_flags & RRDSET_FLAG_PENDING_LABEL_RECHECK);

        if (!needs_init && !needs_recheck)
            continue;

        worker_is_busy(UV_EVENT_HEALTH_DELAYED_INIT_RRDSET);

        // recheck path subsumes init: reset detaches all current alerts on the
        // chart and reattaches by re-evaluating every prototype against the
        // current labels, which also picks up first-attach matches.
        if (needs_recheck)
            health_prototype_reset_alerts_for_rrdset(st);
        else
            health_prototype_alerts_for_rrdset_incrementally(st);

        if (health_should_stop())
            break;
    }
    rrdset_foreach_done(st);
}

static void health_initialize_rrdhost(RRDHOST *host) {
    health_plugin_init();

    if(!host->health.enabled ||
        rrdhost_flag_check(host, RRDHOST_FLAG_INITIALIZED_HEALTH) ||
        health_should_stop())
        return;

    host->health_log.max = health_globals.config.health_log_entries_max;
    host->health_log.health_log_retention_s = health_globals.config.health_log_retention_s;
    host->health.default_exec = string_dup(health_globals.config.default_exec);
    host->health.default_recipient = string_dup(health_globals.config.default_recipient);
    host->health.use_summary_for_notifications = health_globals.config.use_summary_for_notifications;

    host->health_log.next_log_id = get_uint32_id();
    host->health_log.next_alarm_id = 0;

    rw_spinlock_init(&host->health_log.spinlock);
    sql_health_alarm_log_load(host);
    rrdhost_flag_set(host, RRDHOST_FLAG_INITIALIZED_HEALTH);


    if (health_should_stop())
        return;

    health_apply_prototypes_to_host(host);
}

static void do_eval_expression(
    RRDSET *st,
    RRDCALC *rc,
    EVAL_EXPRESSION *expression,
    size_t job_type,
    RRDCALC_FLAGS error_type,
    RRDCALC_STATUS *calc_status,
    NETDATA_DOUBLE *result)
{
    if (!expression || (!calc_status && !result))
        return;

    worker_is_busy(job_type);

    if(unlikely(!rrdcalc_rrdset_read_lock_if_matches(rc, st))) {
        rc->run_flags |= error_type;
        if (result)
            *result = NAN;

        return;
    }
    rrdcalc_rrdset_read_unlock(st);

    if (unlikely(!expression_evaluate(expression))) {
        // calculation failed
        rc->run_flags |= error_type;
        if (result)
            *result = NAN;

        return;
    }

    rc->run_flags &= ~error_type;
    if (calc_status)
        *calc_status = rrdcalc_value2status(expression_result(expression));
    else
        *result = expression_result(expression);
}

// Transitions created while a loop walks the alert dictionary are linked into the health log there, but saved to SQLite
// only after the walk: a save can take seconds on slow storage, and chart cleanup waits for this dictionary's write lock
// while it holds the chart dictionary's, so ML, collectors and the web API would stall behind every save. The saves
// stay synchronous and in creation order; each loop drains its own before the next loop starts. Each
// worker processes one host at a time, start to end, so one buffer per thread is reused.
static __thread struct {
    struct {
        ALARM_ENTRY *update_ae;
        ALARM_ENTRY *ae;
    } *array;
    size_t used;
    size_t size;
} health_pending_saves = { 0 };

static void health_pending_saves_add(RRDHOST *host, ALARM_ENTRY *ae) {
    if(unlikely(health_pending_saves.used == health_pending_saves.size)) {
        health_pending_saves.size = health_pending_saves.size ? health_pending_saves.size * 2 : 64;
        health_pending_saves.array = reallocz(
            health_pending_saves.array, health_pending_saves.size * sizeof(*health_pending_saves.array));
    }

    health_pending_saves.array[health_pending_saves.used].update_ae = health_alarm_log_add_entry_linked(host, ae);
    health_pending_saves.array[health_pending_saves.used].ae = ae;
    health_pending_saves.used++;
}

static void health_pending_saves_drain(RRDHOST *host, struct health_stmt_set *stmts) {
    for(size_t i = 0; i < health_pending_saves.used; i++)
        health_alarm_log_save_linked(host, health_pending_saves.array[i].update_ae, health_pending_saves.array[i].ae, stmts);

    health_pending_saves.used = 0;
}

// Process health alerts for a single host.
// Called from health_event_loop_uv.c worker callbacks for each host.
//
// The caller owns `owa` and provides it so a single arena can be reused
// across all hosts a single UV worker processes. The arena is reset
// between alerts inside this function, so peak memory stays bounded by one
// alert's scratch no matter how many hosts flow through it.
void health_event_loop_for_host(RRDHOST *host, bool apply_hibernation_delay, time_t now, time_t *next_run, struct health_stmt_set *stmts, ONEWAYALLOC *owa) {
    size_t runnable = 0;
    struct health_alert_status_counts status_counts = { 0 };
    bool snapshot_complete = true;

    if(unlikely(!rrdhost_should_run_health(host)))
        return;

    rrdhost_set_health_evloop_iteration(host);

    if (unlikely(__atomic_load_n(&host->health.pending_transitions, __ATOMIC_RELAXED))) {
        nd_log(NDLS_DAEMON, NDLP_DEBUG,
               "Host \"%s\" has pending alert transitions to save, postponing health checks",
               rrdhost_hostname(host));
        return;
    }

    if (unlikely(!rrdhost_flag_check(host, RRDHOST_FLAG_INITIALIZED_HEALTH)))
        health_initialize_rrdhost(host);

    health_execute_delayed_initializations(host);

    if (unlikely(apply_hibernation_delay)) {
        nd_log(NDLS_DAEMON, NDLP_DEBUG,
               "[%s]: Postponing health checks for %"PRId32" seconds.",
               rrdhost_hostname(host),
               health_globals.config.postpone_alarms_during_hibernation_for_seconds);

        host->health.delay_up_to =
            nd_time_t_add_saturating(now, health_globals.config.postpone_alarms_during_hibernation_for_seconds);
    }

    if (unlikely(host->health.delay_up_to)) {
        if (unlikely(now < host->health.delay_up_to))
            return;

        nd_log(NDLS_DAEMON, NDLP_DEBUG,
               "[%s]: Resuming health checks after delay.",
               rrdhost_hostname(host));

        host->health.delay_up_to = 0;
    }

    worker_is_busy(UV_EVENT_HEALTH_HOST_LOCK);
    {
        struct aclk_sync_cfg_t *aclk_host_config = __atomic_load_n(&host->aclk_host_config, __ATOMIC_ACQUIRE);
        if (aclk_host_config && aclk_alert_snapshot_state_get(aclk_host_config) == ACLK_ALERT_SNAPSHOT_READY)
            return;
    }

    // Reuse query scratch across alerts. All arena pages are retained until
    // the caller destroys the arena at the end of this health batch.

    // the first loop is to lookup values from the db
    RRDCALC *rc;
    foreach_rrdcalc_in_rrdhost_read(host, rc) {
        // The previous alert's RRDR is dead; its pages can now be reused.
        onewayalloc_reset(owa);

        if(unlikely(health_should_stop() || !rrdhost_should_run_health(host))) {
            snapshot_complete = false;
            break;
        }

        RRDSET *st = NULL;
        RRDSET_ACQUIRED *rsa = rrdcalc_rrdset_acquire_linked(host, rc, &st);
        if(unlikely(!rsa)) {
            if (unlikely(rc->run_flags & RRDCALC_FLAG_RUNNABLE)) {
                rc->run_flags &= ~RRDCALC_FLAG_RUNNABLE;
                rrdcalc_runtime_snapshot_publish_run_flags(rc);
            }

            continue;
        }

        ALARM_ENTRY *removed_ae = NULL;
        time_t removed_when = 0;

        if(unlikely(!rrdcalc_rrdset_read_lock_if_matches(rc, st))) {
            rrdset_acquired_release(rsa);
            if (unlikely(rc->run_flags & RRDCALC_FLAG_RUNNABLE)) {
                rc->run_flags &= ~RRDCALC_FLAG_RUNNABLE;
                rrdcalc_runtime_snapshot_publish_run_flags(rc);
            }

            continue;
        }

        health_alert_status_counts_add(&status_counts, rc->status);

        rrdcalc_update_info_using_rrdset_labels(rc);

        if (health_silencers_update_disabled_silenced(host, rc)) {
            rrdcalc_rrdset_read_unlock(st);
            rrdset_acquired_release(rsa);
            rrdcalc_runtime_snapshot_publish_run_flags(rc);
            continue;
        }

        // create an alert removed event if the chart is obsolete and
        // has stopped being collected for 60 seconds
        if (unlikely(rc->status != RRDCALC_STATUS_REMOVED &&
                     rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE) &&
                     nd_time_t_add_compare(st->last_collected_time.tv_sec, 60, now) < 0)) {

            if (!rrdcalc_isrepeating(rc)) {
                worker_is_busy(UV_EVENT_HEALTH_ALARM_LOG_ENTRY);
                time_t now_tmp = now_realtime_sec();
                removed_when = now_tmp;

                removed_ae = health_create_alarm_entry(
                    host,
                    rc,
                    now_tmp,
                    nd_time_t_elapsed_saturating(now_tmp, rc->last_status_change),
                    rc->value,
                    NAN,
                    rc->status,
                    RRDCALC_STATUS_REMOVED,
                    0,
                    rrdcalc_isrepeating(rc) ? HEALTH_ENTRY_FLAG_IS_REPEATING : 0);

            }
        }

        rrdcalc_rrdset_read_unlock(st);

        if (removed_ae) {
            health_pending_saves_add(host, removed_ae);
            health_log_alert(host, removed_ae);
            health_alert_status_counts_sub(&status_counts, rc->status);
            rc->old_status = rc->status;
            rc->status = RRDCALC_STATUS_REMOVED;
            rc->last_status_change = removed_when;
            rc->last_status_change_value = rc->value;
            rc->last_updated = removed_when;
            rc->value = NAN;
        }

        if (unlikely(!rrdcalc_isrunnable(rc, st, now, next_run))) {
            if (unlikely(rc->run_flags & RRDCALC_FLAG_RUNNABLE))
                rc->run_flags &= ~RRDCALC_FLAG_RUNNABLE;
            if(removed_ae)
                rrdcalc_runtime_snapshot_publish(rc, removed_ae->global_id, &removed_ae->transition_id);
            else
                rrdcalc_runtime_snapshot_publish_run_flags(rc);
            rrdset_acquired_release(rsa);
            continue;
        }

        runnable++;
        rc->old_value = rc->value;
        rc->run_flags |= RRDCALC_FLAG_RUNNABLE;

        // ------------------------------------------------------------
        // if there is database lookup, do it

        if (unlikely(RRDCALC_HAS_DB_LOOKUP(rc))) {
            worker_is_busy(UV_EVENT_HEALTH_DB_QUERY);

            /* time_t old_db_timestamp = rc->db_before; */
            int value_is_null = 0;

            // the condition as the user wrote it; only the groupings
            // that take a bare number still need formatting
            char group_options_buf[100];
            const char *group_options = rrdcalc_time_group_options(rc);
            if(!group_options) {
                switch(rc->config.time_group) {
                    case RRDR_GROUPING_PERCENTILE:
                    case RRDR_GROUPING_TRIMMED_MEAN:
                    case RRDR_GROUPING_TRIMMED_MEDIAN:
                        snprintfz(group_options_buf, sizeof(group_options_buf),
                                  NETDATA_DOUBLE_FORMAT_AUTO,
                                  rc->config.time_group_value);
                        group_options = group_options_buf;
                        break;

                    case RRDR_GROUPING_COUNTIF:
                    case RRDR_GROUPING_PERCENTAGE_OF_TIME:
                    case RRDR_GROUPING_NUMBER_OF_FLAPS:
                    case RRDR_GROUPING_NUMBER_OF_TIMES:
                        // an alert stored before the expression column
                        // existed carries only the condition/value pair
                        snprintfz(group_options_buf, sizeof(group_options_buf),
                                  "%s" NETDATA_DOUBLE_FORMAT_AUTO,
                                  alerts_group_conditions_id2txt(rc->config.time_group_condition),
                                  rc->config.time_group_value);
                        group_options = group_options_buf;
                        break;

                    default:
                        break;
                }
            }

            int ret = rrdset2value_api_v1_with_owa(owa,
                                          st, NULL, &rc->value, rrdcalc_dimensions(rc), 1,
                                          rc->config.after, rc->config.before, rc->config.time_group, group_options,
                                          0, rc->config.options | RRDR_OPTION_SELECTED_TIER,
                                          &rc->db_after,&rc->db_before,
                                          NULL, NULL, NULL,
                                          &value_is_null, NULL, 0, 0,
                                          QUERY_SOURCE_HEALTH, STORAGE_PRIORITY_SYNCHRONOUS);

            if (unlikely(ret != 200)) {
                // database lookup failed
                rc->value = NAN;
                rc->run_flags |= RRDCALC_FLAG_DB_ERROR;

            } else
                rc->run_flags &= ~RRDCALC_FLAG_DB_ERROR;

            if (unlikely(value_is_null)) {
                // collected value is null
                rc->value = NAN;
                rc->run_flags |= RRDCALC_FLAG_DB_NAN;

            } else
                rc->run_flags &= ~RRDCALC_FLAG_DB_NAN;

        }

        // ------------------------------------------------------------
        // if there is calculation expression, run it

        do_eval_expression(st, rc, rc->config.calculation, UV_EVENT_HEALTH_CALC_EVAL, RRDCALC_FLAG_CALC_ERROR, NULL, &rc->value);
        rrdset_acquired_release(rsa);
    }
    foreach_rrdcalc_in_rrdhost_done(rc);
    health_pending_saves_drain(host, stmts);

    struct health_raised_summary *hrm = alerts_raised_summary_create(host);

    if (unlikely(runnable && !health_should_stop())) {
        foreach_rrdcalc_in_rrdhost_read(host, rc) {
            if(unlikely(health_should_stop() || !rrdhost_should_run_health(host))) {
                snapshot_complete = false;
                break;
            }

            if (unlikely(!(rc->run_flags & RRDCALC_FLAG_RUNNABLE)))
                continue;

            if (rc->run_flags & RRDCALC_FLAG_DISABLED) {
                continue;
            }

            RRDSET *st = NULL;
            RRDSET_ACQUIRED *rsa = rrdcalc_rrdset_acquire_linked(host, rc, &st);
            if(unlikely(!rsa)) {
                rc->run_flags &= ~RRDCALC_FLAG_RUNNABLE;
                rrdcalc_runtime_snapshot_publish_run_flags(rc);
                continue;
            }

            RRDCALC_STATUS warning_status = RRDCALC_STATUS_UNDEFINED;
            RRDCALC_STATUS critical_status = RRDCALC_STATUS_UNDEFINED;

            do_eval_expression(st, rc, rc->config.warning, UV_EVENT_HEALTH_WARNING_EVAL, RRDCALC_FLAG_WARN_ERROR, &warning_status, NULL);
            do_eval_expression(st, rc, rc->config.critical, UV_EVENT_HEALTH_CRITICAL_EVAL, RRDCALC_FLAG_CRIT_ERROR, &critical_status, NULL);

            // --------------------------------------------------------
            // decide the final alarm status

            RRDCALC_STATUS status = RRDCALC_STATUS_UNDEFINED;

            switch (warning_status) {
                case RRDCALC_STATUS_CLEAR:
                    status = RRDCALC_STATUS_CLEAR;
                    break;

                case RRDCALC_STATUS_RAISED:
                    status = RRDCALC_STATUS_WARNING;
                    break;

                default:
                    break;
            }

            switch (critical_status) {
                case RRDCALC_STATUS_CLEAR:
                    if (status == RRDCALC_STATUS_UNDEFINED)
                        status = RRDCALC_STATUS_CLEAR;
                    break;

                case RRDCALC_STATUS_RAISED:
                    status = RRDCALC_STATUS_CRITICAL;
                    break;

                default:
                    break;
            }

            // --------------------------------------------------------
            // check if the new status and the old differ

            ALARM_ENTRY *transition_ae = NULL;
            if (status != rc->status) {
                if(unlikely(!rrdcalc_rrdset_read_lock_if_matches(rc, st))) {
                    rc->run_flags &= ~RRDCALC_FLAG_RUNNABLE;
                    rrdcalc_runtime_snapshot_publish_run_flags(rc);
                    rrdset_acquired_release(rsa);
                    continue;
                }

                worker_is_busy(UV_EVENT_HEALTH_ALARM_LOG_ENTRY);
                int delay;

                // apply trigger hysteresis

                if (now > rc->delay_up_to_timestamp) {
                    rc->delay_up_current = rc->config.delay_up_duration;
                    rc->delay_down_current = rc->config.delay_down_duration;
                    rc->delay_last = 0;
                    rc->delay_up_to_timestamp = 0;
                } else {
                    rc->delay_up_current = health_delay_apply_multiplier(
                        rc->delay_up_current, rc->config.delay_multiplier, rc->config.delay_max_duration);
                    rc->delay_down_current = health_delay_apply_multiplier(
                        rc->delay_down_current, rc->config.delay_multiplier, rc->config.delay_max_duration);
                }

                if (status > rc->status)
                    delay = rc->delay_up_current;
                else
                    delay = rc->delay_down_current;

                // COMMENTED: because we do need to send raising alarms
                // if (now + delay < rc->delay_up_to_timestamp)
                //      delay = (int)(rc->delay_up_to_timestamp - now);

                rc->delay_last = delay;
                rc->delay_up_to_timestamp = nd_time_t_add_saturating(now, delay);

                transition_ae = health_create_alarm_entry(
                    host,
                    rc,
                    now,
                    nd_time_t_elapsed_saturating(now, rc->last_status_change),
                    rc->old_value,
                    rc->value,
                    rc->status,
                    status,
                    rc->delay_last,
                    (
                        ((rc->config.alert_action_options & ALERT_ACTION_OPTION_NO_CLEAR_NOTIFICATION) ? HEALTH_ENTRY_FLAG_NO_CLEAR_NOTIFICATION : 0) |
                        ((rc->run_flags & RRDCALC_FLAG_SILENCED) ? HEALTH_ENTRY_FLAG_SILENCED : 0) |
                        (rrdcalc_isrepeating(rc) ? HEALTH_ENTRY_FLAG_IS_REPEATING : 0)
                    )
                );
                rrdcalc_rrdset_read_unlock(st);

                health_pending_saves_add(host, transition_ae);
                health_log_alert(host, transition_ae);

                nd_log(NDLS_DAEMON, NDLP_DEBUG,
                       "[%s]: Alert event for [%s.%s], value [%s], status [%s].",
                       rrdhost_hostname(host), ae_chart_id(transition_ae), ae_name(transition_ae),
                       ae_new_value_string(transition_ae), rrdcalc_status2string(transition_ae->new_status));

                health_alert_status_counts_sub(&status_counts, rc->status);
                health_alert_status_counts_add(&status_counts, status);

                rc->last_status_change_value = rc->value;
                rc->last_status_change = now;
                rc->old_status = rc->status;
                rc->status = status;

                if(unlikely(rrdcalc_isrepeating(rc))) {
                    rc->last_repeat = now;
                    if (rc->status == RRDCALC_STATUS_CLEAR)
                        rc->run_flags |= RRDCALC_FLAG_RUN_ONCE;
                }
            }

            rc->last_updated = now;
            rc->next_update = nd_time_t_add_saturating(now, rc->config.update_every);
            rrdcalc_runtime_snapshot_publish(
                rc,
                transition_ae ? transition_ae->global_id : 0,
                transition_ae ? &transition_ae->transition_id : NULL);

            if (*next_run > rc->next_update)
                *next_run = rc->next_update;

            rrdset_acquired_release(rsa);
        }
        foreach_rrdcalc_in_rrdhost_done(rc);

        // before the drain: see health_alarm_log_collect_notifications()
        if(likely(snapshot_complete))
            health_alarm_log_collect_notifications(host);
        health_pending_saves_drain(host, stmts);

        // the raised summary is no longer built here - health_send_notification()
        // populates it on first use, so a host with nothing to notify never
        // walks and sorts its whole alert list

        // process repeating alarms
        //
        // Notifications are COLLECTED here and dispatched after the traversal, never inside it:
        // health_send_notification() spawns a process and health_alarm_wait_for_execution() waits
        // for it, so doing that in the loop body holds the alert dictionary read lock for
        // (number of repeating alerts) x (notification duration), with no aggregate bound - the
        // per-notification timeout bounds each notification, not the traversal, and a timeout of 0
        // means wait forever. Anything needing this dictionary's WRITE lock - a DynCfg alert edit,
        // a health config reload, an alert unlink - stalls for that whole time. The worst of these
        // is the cleanup of an obsolete chart: it unlinks the chart's alerts while holding the
        // chart dictionary's write lock, so ML, collectors and the web API stall behind it too,
        // until the deadlock detector aborts the agent after an hour.
        //
        // This shortens the LOCK HOLD only. The health thread is busy for exactly as long as
        // before: the drain below still sends and waits one alert at a time, so per-host and
        // cross-host health cycle time is unchanged. Two earlier traversals in this function still
        // do synchronous DB and SQLite work under the same lock, and are not addressed here.
        //
        // The queue is bounded, and collection therefore runs in ROUNDS: collect up to
        // HEALTH_REPEAT_NOTIFY_BATCH_MAX, release the lock, drain, and repeat while a round filled
        // the batch. A single capped pass would starve alerts past the cap: every traversal restarts
        // at the dictionary head, so under sustained load the same leading alerts would be admitted
        // every cycle and later ones never reached. Rounds cannot loop forever because `now` is
        // fixed for this call: an admitted alert gets last_repeat = now, so
        // `last_repeat + repeat_every <= now` is false for it for the rest of this call, and the due
        // set strictly shrinks by one full batch per round.
        // The cap bounds how many entries are held at once. Each costs an ALARM_ENTRY (320 bytes),
        // a 16-byte slot in the deferred array, and two newly formatted value strings of up to 100
        // bytes each (its other strings are refcounted copies of existing ones), so a round holds
        // well under 1 MB per host, regardless of how many alerts are due.
        //
        // ACCEPTED BEHAVIOUR: the state below (rc->last_repeat, times_repeat, RRDCALC_FLAG_RUN_ONCE)
        // is updated during COLLECTION, for the whole batch, before anything is dispatched. If the
        // host stops being eligible part-way through the drain - rrdhost_should_run_health() goes
        // false the moment the collector goes offline or ingestion stops, i.e. a streaming child
        // disconnecting - the remaining entries are freed without notifying. A skipped reminder is
        // then DELAYED by up to one repeat_every (last_repeat was advanced, so it is not lost) and
        // times_repeat is over-counted by the skipped attempt. Only WARNING/CRITICAL reminders get
        // here: the one-shot CLEAR branch below is unreachable, because every transition of a
        // repeating alert to CLEAR sets RRDCALC_FLAG_RUN_ONCE and nothing clears it while the alert
        // stays CLEAR. Before this refactor the mutation and the send were adjacent statements, so
        // the window was microseconds rather than a whole drain. This is accepted deliberately: the
        // skip only occurs when health is stopping or is no longer running for this host (it was disabled,
        // or the host stopped being collected), when notifying it is questionable anyway, and
        // moving the mutations into the drain would invalidate the rounds-termination
        // argument above (an alert unlinked but not yet deleted could be re-collected every round).
        #define HEALTH_REPEAT_NOTIFY_BATCH_MAX 1000

        // Each deferred entry carries a reference to its alert's dictionary item, so the RRDCALC
        // stays alive (it may be marked deleted, but not freed) and can be re-tested at dispatch.
        struct deferred_notification {
            ALARM_ENTRY *ae;
            const DICTIONARY_ITEM *rca;
        };

        bool repeat_batch_was_full = true;

        while(repeat_batch_was_full) {
        struct deferred_notification *deferred = NULL;
        size_t deferred_used = 0, deferred_size = 0;

        foreach_rrdcalc_in_rrdhost_read(host, rc) {
            if(unlikely(health_should_stop() || !rrdhost_should_run_health(host)))
                break;

            RRDCALC_FLAGS run_flags_before = rc->run_flags;
            int repeat_every = 0;
            if(unlikely(rrdcalc_isrepeating(rc) && rc->delay_up_to_timestamp <= now)) {
                if(unlikely(rc->status == RRDCALC_STATUS_WARNING)) {
                    rc->run_flags &= ~RRDCALC_FLAG_RUN_ONCE;
                    repeat_every = (int)rc->config.warn_repeat_every;
                }
                else if(unlikely(rc->status == RRDCALC_STATUS_CRITICAL)) {
                    rc->run_flags &= ~RRDCALC_FLAG_RUN_ONCE;
                    repeat_every = (int)rc->config.crit_repeat_every;
                }
                else if(unlikely(rc->status == RRDCALC_STATUS_CLEAR)) {
                    if(!(rc->run_flags & RRDCALC_FLAG_RUN_ONCE) &&
                        (rc->old_status == RRDCALC_STATUS_CRITICAL || rc->old_status == RRDCALC_STATUS_WARNING))
                        repeat_every = 1;
                }
            }
            else
                continue;

            if(rc->run_flags != run_flags_before)
                rrdcalc_runtime_snapshot_publish_run_flags(rc);

            if(unlikely(repeat_every > 0 && nd_time_t_add_compare(rc->last_repeat, repeat_every, now) <= 0)) {
                RRDSET *st = NULL;
                // Batch full - leave this alert for the NEXT ROUND of this same call (see the
                // rounds loop above). This check MUST stay above the state mutations below
                // (rc->last_repeat, times_repeat, RRDCALC_FLAG_RUN_ONCE): skipping after those
                // would mark the alert as repeated without ever notifying it, i.e. silently drop a
                // notification. Skipping here leaves last_repeat untouched, so the alert is still due
                // when the next round traverses. (The arming above may already have cleared RUN_ONCE
                // for a WARNING/CRITICAL alert, as it does on every pass; admission sets it again.)
                if(unlikely(deferred_used >= HEALTH_REPEAT_NOTIFY_BATCH_MAX))
                    continue;

                RRDSET_ACQUIRED *rsa = rrdcalc_rrdset_acquire_linked(host, rc, &st);
                if(unlikely(!rsa))
                    continue;

                if(unlikely(!rrdcalc_rrdset_read_lock_if_matches(rc, st))) {
                    rrdset_acquired_release(rsa);
                    continue;
                }

                worker_is_busy(UV_EVENT_HEALTH_ALARM_LOG_ENTRY);
                rc->last_repeat = now;
                if (likely(rc->times_repeat < UINT32_MAX)) rc->times_repeat++;

                ALARM_ENTRY *ae = health_create_alarm_entry(
                    host,
                    rc,
                    now,
                    nd_time_t_elapsed_saturating(now, rc->last_status_change),
                    rc->old_value,
                    rc->value,
                    rc->old_status,
                    rc->status,
                    rc->delay_last,
                    (
                        ((rc->config.alert_action_options & ALERT_ACTION_OPTION_NO_CLEAR_NOTIFICATION) ? HEALTH_ENTRY_FLAG_NO_CLEAR_NOTIFICATION : 0) |
                        ((rc->run_flags & RRDCALC_FLAG_SILENCED) ? HEALTH_ENTRY_FLAG_SILENCED : 0) |
                        (rrdcalc_isrepeating(rc) ? HEALTH_ENTRY_FLAG_IS_REPEATING : 0)
                    )
                );
                rrdcalc_rrdset_read_unlock(st);
                rrdset_acquired_release(rsa);

                health_alarm_entry_assign_unique_id(host, ae);
                health_log_alert(host, ae);
                ae->last_repeat = rc->last_repeat;
                if (!(rc->run_flags & RRDCALC_FLAG_RUN_ONCE) && rc->status == RRDCALC_STATUS_CLEAR) {
                    ae->flags |= HEALTH_ENTRY_RUN_ONCE;
                }
                rc->run_flags |= RRDCALC_FLAG_RUN_ONCE;
                rrdcalc_runtime_snapshot_publish_repeat_state(rc);

                // Carry the entry out of the traversal. This is safe because `ae` is NOT owned by
                // the dictionary and is not reachable from anywhere else: health_alarm_log_link_entry()
                // (behind health_alarm_log_add_entry() and health_alarm_log_add_entry_linked()) is the
                // only function that links an entry into host->health_log.alarms, and this repeating
                // path never calls it - it only assigns an id and logs. (The "nounlink" in
                // the free below means that function does not unlink; it does not by itself prove
                // the entry was never linked. The free asserts ae->next/ae->prev are NULL, which
                // holds here.) `ae` also borrows no RRDCALC*/RRDSET*: every field is a scalar or a
                // refcounted STRING. Everything touching `rc`, which IS dictionary-owned, stays
                // above this point.
                if(deferred_used == deferred_size) {
                    deferred_size = deferred_size ? deferred_size * 2 : 64;
                    deferred = reallocz(deferred, deferred_size * sizeof(*deferred));
                }
                deferred[deferred_used].ae = ae;
                deferred[deferred_used].rca =
                    dictionary_acquired_item_dup(host->rrdcalc_root_index, rc_dfe.item);
                deferred_used++;
            }
        }
        foreach_rrdcalc_in_rrdhost_done(rc);

        // Another round is needed only if this one filled the batch.
        repeat_batch_was_full = (deferred_used == HEALTH_REPEAT_NOTIFY_BATCH_MAX);

        // ---- the alert dictionary is no longer held ----
        for(size_t i = 0; i < deferred_used ; i++) {
            ALARM_ENTRY *ae = deferred[i].ae;
            RRDCALC *drc = dictionary_acquired_item_value(deferred[i].rca);

            // Same guard the traversal above uses: stop dispatching if health is shutting down or
            // this host stopped being eligible (e.g. a child disconnected while we were draining).
            // Skipping the send also skips the wait - health_alarm_wait_for_execution() on an entry
            // that never spawned anything logs an error and marks it EXEC_FAILED. Only wait for
            // what we actually started. Every entry is still freed either way.
            if(likely(!health_should_stop() && rrdhost_should_run_health(host))) {
                // Re-test that the alert is still linked to its chart. Now that the dictionary lock
                // is released, it can be deleted while an earlier notification is still running -
                // rrdcalc_unlink_from_rrdset() clears rc->rrdset, which is exactly what this returns
                // NULL for, so no reminder goes out for an alert that no longer exists. This narrows
                // the window rather than closing it - an unlink landing between this check and the
                // send still gets through.
                RRDSET *dst = NULL;
                RRDSET_ACQUIRED *drsa = rrdcalc_rrdset_acquire_linked(host, drc, &dst);
                if(likely(drsa)) {
                    rrdset_acquired_release(drsa);
                    health_send_notification(host, ae, hrm, stmts);
                    health_alarm_wait_for_execution(ae);

                    // the notification cap may have let another worker reap this entry: it is freed below,
                    // so wait until that worker is done with it (clearing the flag is its last access)
                    while(atomic_flags_check(&ae->flags, HEALTH_ENTRY_FLAG_EXEC_IN_PROGRESS))
                        sleep_usec(USEC_PER_MS);
                }
            }

            health_alarm_log_free_one_nochecks_nounlink(ae);
            dictionary_acquired_item_release(host->rrdcalc_root_index, deferred[i].rca);
        }
        freez(deferred);

        // Stop rounds if we are shutting down or this host stopped being eligible.
        if(unlikely(health_should_stop() || !rrdhost_should_run_health(host)))
            break;
        }
    }

    if(likely(snapshot_complete)) {
        uint64_t snapshot_generation = health_alert_status_snapshot_begin_update(host);
        health_alert_status_snapshot_finish_update(host, &status_counts, snapshot_generation);
    }

    if(unlikely(health_should_stop() || !rrdhost_should_run_health(host))) {
        if(health_alarm_log_notifications_collected())
            health_alarm_log_discard_notifications();
        alerts_raised_summary_free(hrm);
        return;
    }

    // execute notifications
    // and cleanup

    worker_is_busy(UV_EVENT_HEALTH_ALARM_LOG_PROCESS);
    if(!health_alarm_log_notifications_collected())
        health_alarm_log_collect_notifications(host);
    health_alarm_log_send_notifications(host, hrm, stmts);
    alerts_raised_summary_free(hrm);

    if (!__atomic_load_n(&host->health.pending_transitions, __ATOMIC_RELAXED)) {
        struct aclk_sync_cfg_t *aclk_host_config = __atomic_load_n(&host->aclk_host_config, __ATOMIC_ACQUIRE);
        if (aclk_host_config && aclk_alert_snapshot_mark_ready(aclk_host_config)) {
            rrdhost_flag_set(host, RRDHOST_FLAG_ACLK_STREAM_ALERTS);
        } else {
            worker_is_busy(UV_EVENT_HEALTH_ALARM_LOG_QUEUE);
            if (process_alert_pending_queue(host, stmts))
                rrdhost_flag_set(host, RRDHOST_FLAG_ACLK_STREAM_ALERTS);
        }
    }
    worker_is_idle();
}
