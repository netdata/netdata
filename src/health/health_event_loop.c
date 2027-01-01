// SPDX-License-Identifier: GPL-3.0-or-later

#include "health.h"
#include "health_internals.h"
#include "health-alert-entry.h"

#define WORKER_HEALTH_JOB_RRD_LOCK              0
#define WORKER_HEALTH_JOB_HOST_LOCK             1
#define WORKER_HEALTH_JOB_DB_QUERY              2
#define WORKER_HEALTH_JOB_CALC_EVAL             3
#define WORKER_HEALTH_JOB_WARNING_EVAL          4
#define WORKER_HEALTH_JOB_CRITICAL_EVAL         5
#define WORKER_HEALTH_JOB_ALARM_LOG_ENTRY       6
#define WORKER_HEALTH_JOB_ALARM_LOG_PROCESS     7
#define WORKER_HEALTH_JOB_ALARM_LOG_QUEUE       8
#define WORKER_HEALTH_JOB_WAIT_EXEC             9
#define WORKER_HEALTH_JOB_DELAYED_INIT_RRDSET   10
#define WORKER_HEALTH_JOB_DELAYED_INIT_RRDDIM   11

#if WORKER_UTILIZATION_MAX_JOB_TYPES < 10
#error WORKER_UTILIZATION_MAX_JOB_TYPES has to be at least 10
#endif

static uint64_t health_evloop_iteration = 0;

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
        netdata_log_debug(D_HEALTH, "Health not running alarm '%s.%s'. It is not linked to a chart.", rrdcalc_chart_name(rc), rrdcalc_name(rc));
        return 0;
    }

    if(unlikely(rc->next_update > now)) {
        if (unlikely(*next_run > rc->next_update)) {
            // update the next_run time of the main loop
            // to run this alarm precisely the time required
            *next_run = rc->next_update;
        }

        netdata_log_debug(D_HEALTH, "Health not examining alarm '%s.%s' yet (will do in %" PRIdMAX " secs).",
                          rrdcalc_chart_name(rc), rrdcalc_name(rc),
                          (intmax_t)nd_time_t_elapsed_saturating(rc->next_update, now));
        return 0;
    }

    if(unlikely(rc->config.update_every <= 0)) {
        netdata_log_debug(D_HEALTH, "Health not running alarm '%s.%s'. It does not have an update frequency", rrdcalc_chart_name(rc), rrdcalc_name(rc));
        return 0;
    }

    if(unlikely(rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE))) {
        netdata_log_debug(D_HEALTH, "Health not running alarm '%s.%s'. The chart has been marked as obsolete", rrdcalc_chart_name(rc), rrdcalc_name(rc));
        return 0;
    }

    if(unlikely(!st->last_collected_time.tv_sec || st->counter_done < 2)) {
        netdata_log_debug(D_HEALTH, "Health not running alarm '%s.%s'. Chart is not fully collected yet.", rrdcalc_chart_name(rc), rrdcalc_name(rc));
        return 0;
    }

    int update_every = st->update_every;
    time_t first = rrdset_first_entry_s(st);
    time_t last = rrdset_last_entry_s(st);

    if(unlikely(nd_time_t_add_compare(now, update_every, first) < 0 /* || now - update_every > last */)) {
        netdata_log_debug(D_HEALTH
                          , "Health not examining alarm '%s.%s' yet (wanted time is out of bounds - we need %lu but got %lu - %lu)."
                          , rrdcalc_chart_name(rc), rrdcalc_name(rc), (unsigned long) now, (unsigned long) first
                          , (unsigned long) last);
        return 0;
    }

    if(RRDCALC_HAS_DB_LOOKUP(rc)) {
        intmax_t lookup_offset = (intmax_t)rc->config.before + (intmax_t)rc->config.after;
        time_t needed = nd_time_t_add_saturating(now, lookup_offset);

        if(nd_time_t_add_compare(now, lookup_offset + update_every, first) < 0 ||
           nd_time_t_add_compare(now, lookup_offset - update_every, last) > 0) {
            netdata_log_debug(D_HEALTH,
                "Health not examining alarm '%s.%s' yet (not enough data yet - we need %lu but got %lu - %lu).",
                rrdcalc_chart_name(rc),
                rrdcalc_name(rc),
                (unsigned long) needed,
                (unsigned long) first,
                (unsigned long) last);
            return 0;
        }
    }

    return 1;
}

static void health_sleep(time_t next_run, uint64_t loop __maybe_unused) {
    time_t now = now_realtime_sec();
    if(now < next_run) {
        worker_is_idle();
        netdata_log_debug(D_HEALTH, "Health monitoring iteration no %llu done. Next iteration in %" PRIdMAX " secs",
                          (unsigned long long)loop,
                          (intmax_t)nd_time_t_elapsed_saturating(next_run, now));
        while (now < next_run && service_running(SERVICE_HEALTH)) {
            sleep_usec(USEC_PER_SEC);
            now = now_realtime_sec();
        }
    }
    else {
        netdata_log_debug(D_HEALTH, "Health monitoring iteration no %llu done. Next iteration now",
                          (unsigned long long)loop);
    }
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

        worker_is_busy(WORKER_HEALTH_JOB_DELAYED_INIT_RRDSET);

        // recheck path subsumes init: reset detaches all current alerts on the
        // chart and reattaches by re-evaluating every prototype against the
        // current labels, which also picks up first-attach matches.
        if (needs_recheck)
            health_prototype_reset_alerts_for_rrdset(st);
        else
            health_prototype_alerts_for_rrdset_incrementally(st);

        if (!service_running(SERVICE_HEALTH))
            break;
    }
    rrdset_foreach_done(st);
}

static void health_initialize_rrdhost(RRDHOST *host) {
    health_plugin_init();

    if(!host->health.enabled ||
        rrdhost_flag_check(host, RRDHOST_FLAG_INITIALIZED_HEALTH) ||
        !service_running(SERVICE_HEALTH))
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


    if (!service_running(SERVICE_HEALTH))
        return;

    health_apply_prototypes_to_host(host);
}

static inline int check_if_resumed_from_suspension(void) {
    static usec_t last_realtime = 0, last_monotonic = 0;
    usec_t realtime = now_realtime_usec(), monotonic = now_monotonic_usec();
    int ret = 0;

    // detect if monotonic and realtime have twice the difference
    // in which case we assume the system was just waken from hibernation

    if(last_realtime && last_monotonic && realtime > last_realtime && monotonic >= last_monotonic) {
        usec_t realtime_delta = realtime - last_realtime;
        usec_t monotonic_delta = monotonic - last_monotonic;

        // Equivalent to realtime_delta > 2 * monotonic_delta, without unsigned overflow.
        if(realtime_delta > monotonic_delta && realtime_delta - monotonic_delta > monotonic_delta)
            ret = 1;
    }

    last_realtime = realtime;
    last_monotonic = monotonic;

    return ret;
}

static void do_eval_expression(
    RRDHOST *host,
    RRDSET *st,
    RRDCALC *rc,
    EVAL_EXPRESSION *expression,
    const char *expression_type __maybe_unused,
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

#ifdef NETDATA_INTERNAL_CHECKS
        if(unlikely(debug_flags & D_HEALTH)) {
            RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
            netdata_log_debug(D_HEALTH,
                              "Health on host '%s', alarm '%s.%s': %s expression failed with error: %s",
                              string2str(identity.hostname), rrdcalc_chart_name(rc), rrdcalc_name(rc), expression_type,
                              expression_error_msg(expression)
            );
            rrdhost_identity_release(&identity);
        }
#endif
        return;
    }

    rc->run_flags &= ~error_type;
#ifdef NETDATA_INTERNAL_CHECKS
    if(unlikely(debug_flags & D_HEALTH)) {
        RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
        netdata_log_debug(D_HEALTH,
                          "Health on host '%s', alarm '%s.%s': %s expression gave value "
                          NETDATA_DOUBLE_FORMAT ": %s (source: %s)",
                          string2str(identity.hostname),
                          rrdcalc_chart_name(rc),
                          rrdcalc_name(rc),
                          expression_type,
                          expression_result(expression),
                          expression_error_msg(expression),
                          rrdcalc_source(rc));
        rrdhost_identity_release(&identity);
    }
#endif
    if (calc_status)
        *calc_status = rrdcalc_value2status(expression_result(expression));
    else
        *result = expression_result(expression);
}

// Transitions created while a loop walks the alert dictionary are linked into the health log there, but saved to SQLite
// only after the walk: a save can take seconds on slow storage, and chart cleanup waits for this dictionary's write lock
// while it holds the chart dictionary's, so ML, collectors and the web API would stall behind every save. The saves
// stay synchronous and in creation order; each loop drains its own before the next loop starts. Only the health thread
// runs these loops, so one buffer is reused.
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

static void health_pending_saves_drain(RRDHOST *host) {
    for(size_t i = 0; i < health_pending_saves.used; i++)
        health_alarm_log_save_linked(host, health_pending_saves.array[i].update_ae, health_pending_saves.array[i].ae);

    health_pending_saves.used = 0;
}

// returns the number of runnable alerts
//
// The caller owns `owa` and provides it so a single arena can be reused
// across all hosts of one iteration (and, in the multi-threaded variant,
// across all hosts a single worker processes). The arena is reset between
// alerts inside this function, so peak memory stays bounded by one alert's
// scratch no matter how many hosts flow through it.
static void health_event_loop_for_host(RRDHOST *host, bool apply_hibernation_delay, time_t now, time_t *next_run, ONEWAYALLOC *owa) {
    size_t runnable = 0;
    struct health_alert_status_counts status_counts = { 0 };
    bool snapshot_complete = true;

    if(unlikely(!rrdhost_should_run_health(host)))
        return;

    rrdhost_set_health_evloop_iteration(host);

    //#define rrdhost_pending_alert_transitions(host) (__atomic_load_n(&((host)->aclk_config.alert_transition.pending), __ATOMIC_RELAXED))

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

    worker_is_busy(WORKER_HEALTH_JOB_HOST_LOCK);
    {
        struct aclk_sync_cfg_t *aclk_host_config = __atomic_load_n(&host->aclk_host_config, __ATOMIC_ACQUIRE);
        if (aclk_host_config && aclk_alert_snapshot_state_get(aclk_host_config) == ACLK_ALERT_SNAPSHOT_READY)
            return;
    }

    // Reuse query scratch across alerts. All arena pages are retained until
    // the caller destroys the arena at the end of this health iteration.

    // the first loop is to lookup values from the db
    RRDCALC *rc;
    foreach_rrdcalc_in_rrdhost_read(host, rc) {
        // The previous alert's RRDR is dead; its pages can now be reused.
        onewayalloc_reset(owa);

        if(unlikely(!service_running(SERVICE_HEALTH) || !rrdhost_should_run_health(host))) {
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
                worker_is_busy(WORKER_HEALTH_JOB_ALARM_LOG_ENTRY);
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
            worker_is_busy(WORKER_HEALTH_JOB_DB_QUERY);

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

#ifdef NETDATA_INTERNAL_CHECKS
                if(unlikely(debug_flags & D_HEALTH)) {
                    RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
                    netdata_log_debug(D_HEALTH, "Health on host '%s', alarm '%s.%s': database lookup returned error %d",
                                      string2str(identity.hostname), rrdcalc_chart_name(rc), rrdcalc_name(rc), ret
                    );
                    rrdhost_identity_release(&identity);
                }
#endif
            } else
                rc->run_flags &= ~RRDCALC_FLAG_DB_ERROR;

            if (unlikely(value_is_null)) {
                // collected value is null
                rc->value = NAN;
                rc->run_flags |= RRDCALC_FLAG_DB_NAN;

#ifdef NETDATA_INTERNAL_CHECKS
                if(unlikely(debug_flags & D_HEALTH)) {
                    RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
                    netdata_log_debug(D_HEALTH,
                                      "Health on host '%s', alarm '%s.%s': database lookup returned empty value (possibly value is not collected yet)",
                                      string2str(identity.hostname), rrdcalc_chart_name(rc), rrdcalc_name(rc)
                    );
                    rrdhost_identity_release(&identity);
                }
#endif
            } else
                rc->run_flags &= ~RRDCALC_FLAG_DB_NAN;

#ifdef NETDATA_INTERNAL_CHECKS
            if(unlikely(debug_flags & D_HEALTH)) {
                RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
                netdata_log_debug(D_HEALTH, "Health on host '%s', alarm '%s.%s': database lookup gave value " NETDATA_DOUBLE_FORMAT,
                                  string2str(identity.hostname), rrdcalc_chart_name(rc), rrdcalc_name(rc), rc->value
                );
                rrdhost_identity_release(&identity);
            }
#endif
        }

        // ------------------------------------------------------------
        // if there is calculation expression, run it

        do_eval_expression(host, st, rc, rc->config.calculation, "calculation", WORKER_HEALTH_JOB_CALC_EVAL, RRDCALC_FLAG_CALC_ERROR, NULL, &rc->value);
        rrdset_acquired_release(rsa);
    }
    foreach_rrdcalc_in_rrdhost_done(rc);
    health_pending_saves_drain(host);

    struct health_raised_summary *hrm = alerts_raised_summary_create(host);

    if (unlikely(runnable && service_running(SERVICE_HEALTH))) {
        foreach_rrdcalc_in_rrdhost_read(host, rc) {
            if(unlikely(!service_running(SERVICE_HEALTH) || !rrdhost_should_run_health(host))) {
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

            do_eval_expression(host, st, rc, rc->config.warning, "warning", WORKER_HEALTH_JOB_WARNING_EVAL, RRDCALC_FLAG_WARN_ERROR, &warning_status, NULL);
            do_eval_expression(host, st, rc, rc->config.critical, "critical", WORKER_HEALTH_JOB_CRITICAL_EVAL, RRDCALC_FLAG_CRIT_ERROR, &critical_status, NULL);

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

                worker_is_busy(WORKER_HEALTH_JOB_ALARM_LOG_ENTRY);
                int delay = (status > rc->status) ? rc->config.delay_up_duration
                                                  : rc->config.delay_down_duration;

                // apply trigger hysteresis only for transitions entering or leaving
                // a raised state (skip internal/startup transitions such as
                // UNINITIALIZED -> CLEAR/UNDEFINED and UNDEFINED -> CLEAR)
                if (status >= RRDCALC_STATUS_CLEAR &&
                    (status > RRDCALC_STATUS_CLEAR || rc->status > RRDCALC_STATUS_CLEAR)) {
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
                }

                transition_ae = health_create_alarm_entry(
                    host,
                    rc,
                    now,
                    nd_time_t_elapsed_saturating(now, rc->last_status_change),
                    rc->old_value,
                    rc->value,
                    rc->status,
                    status,
                    delay,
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
        health_pending_saves_drain(host);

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
            if(unlikely(!service_running(SERVICE_HEALTH) || !rrdhost_should_run_health(host)))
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


                worker_is_busy(WORKER_HEALTH_JOB_ALARM_LOG_ENTRY);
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
            if(likely(service_running(SERVICE_HEALTH) && rrdhost_should_run_health(host))) {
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
                    health_send_notification(host, ae, hrm);
                    netdata_log_debug(D_HEALTH, "Notification sent for the repeating alarm %u.", ae->alarm_id);
                    health_alarm_wait_for_execution(ae);
                }
            }

            health_alarm_log_free_one_nochecks_nounlink(ae);
            dictionary_acquired_item_release(host->rrdcalc_root_index, deferred[i].rca);
        }
        freez(deferred);

        // Stop rounds if we are shutting down or this host stopped being eligible.
        if(unlikely(!service_running(SERVICE_HEALTH) || !rrdhost_should_run_health(host)))
            break;
        }
    }

    if(likely(snapshot_complete)) {
        uint64_t snapshot_generation = health_alert_status_snapshot_begin_update(host);
        health_alert_status_snapshot_finish_update(host, &status_counts, snapshot_generation);
    }

    if(unlikely(!service_running(SERVICE_HEALTH) || !rrdhost_should_run_health(host))) {
        if(health_alarm_log_notifications_collected())
            health_alarm_log_discard_notifications();
        alerts_raised_summary_free(hrm);
        return;
    }

    // execute notifications
    // and cleanup

    worker_is_busy(WORKER_HEALTH_JOB_ALARM_LOG_PROCESS);
    if(!health_alarm_log_notifications_collected())
        health_alarm_log_collect_notifications(host);
    health_alarm_log_send_notifications(host, hrm);
    alerts_raised_summary_free(hrm);

    int32_t pending = __atomic_load_n(&host->health.pending_transitions, __ATOMIC_RELAXED);
    if (pending)
        commit_alert_transitions(host);

    if (!__atomic_load_n(&host->health.pending_transitions, __ATOMIC_RELAXED)) {
        struct aclk_sync_cfg_t *aclk_host_config = __atomic_load_n(&host->aclk_host_config, __ATOMIC_ACQUIRE);
        if (aclk_host_config && aclk_alert_snapshot_mark_ready(aclk_host_config)) {
            rrdhost_flag_set(host, RRDHOST_FLAG_ACLK_STREAM_ALERTS);
        } else {
            worker_is_busy(WORKER_HEALTH_JOB_ALARM_LOG_QUEUE);
            if (process_alert_pending_queue(host))
                rrdhost_flag_set(host, RRDHOST_FLAG_ACLK_STREAM_ALERTS);
        }
    }
    worker_is_idle();
}

__thread bool is_health_thread = false;
static void health_event_loop(void) {

    is_health_thread = true;
    while(service_running(SERVICE_HEALTH)) {
        if(!stream_control_health_should_be_running()) {
            worker_is_idle();
            stream_control_throttle();
            continue;
        }

        time_t now = now_realtime_sec();
        bool apply_hibernation_delay = false;
        time_t next_run = nd_time_t_add_saturating(now, health_globals.config.run_at_least_every_seconds);

        if (unlikely(check_if_resumed_from_suspension())) {
            apply_hibernation_delay = true;

            nd_log(NDLS_DAEMON, NDLP_NOTICE,
                   "Postponing alarm checks for %"PRId32" seconds, "
                   "because it seems that the system was just resumed from suspension.",
                   (int32_t)health_globals.config.postpone_alarms_during_hibernation_for_seconds);
            schedule_node_state_update(localhost, 10);
        }

        if (unlikely(health_silencers_all_alarms_disabled())) {
            static int logged=0;
            if (!logged) {
                nd_log(NDLS_DAEMON, NDLP_DEBUG,
                       "Skipping health checks, because all alarms are disabled via API command.");
                logged = 1;
            }
        }

        worker_is_busy(WORKER_HEALTH_JOB_RRD_LOCK);
        uint64_t loop = __atomic_add_fetch(&health_evloop_iteration, 1, __ATOMIC_RELAXED);

        // Bound retained query scratch to this iteration, across all hosts.
        ONEWAYALLOC *iter_owa = onewayalloc_create(0);

        RRDHOST *host;
        dfe_start_reentrant(rrdhost_root_index, host) {
            if(unlikely(!service_running(SERVICE_HEALTH)))
                break;

            // Pin the host for the whole pass. The index reference held by this traversal does not
            // keep the RRDHOST allocated, and the pass waits for notifications with no alert
            // dictionary lock held, so a remover (orphan cleanup, remove-stale-node) could otherwise
            // free the host under us. The lookup and the pin happen under the rrd read lock, as
            // rrdhost_pin_try() requires; a host being removed fails the pin and is skipped.
            rrd_rdlock();
            bool pinned = rrdhost_find_by_guid(host_dfe.name) == host && rrdhost_pin_try(host);
            rrd_rdunlock();
            if(unlikely(!pinned))
                continue;

            health_event_loop_for_host(host, apply_hibernation_delay, now, &next_run, iter_owa);
            rrdhost_pin_release(host);
        }
        dfe_done(host);

        onewayalloc_destroy(iter_owa);

        if(unlikely(!service_running(SERVICE_HEALTH)))
            break;

        // wait for all notifications to finish before allowing health to be cleaned up
        worker_is_busy(WORKER_HEALTH_JOB_WAIT_EXEC);
        wait_for_all_notifications_to_finish_before_allowing_health_to_be_cleaned_up();
        worker_is_idle();
        
        health_sleep(next_run, loop);
    } // forever
}


static void health_main_cleanup(void *pptr) {
    struct netdata_static_thread *static_thread = CLEANUP_FUNCTION_GET_PTR(pptr);
    if(!static_thread) return;

    worker_unregister();
    static_thread->enabled = NETDATA_MAIN_THREAD_EXITING;
    finalize_self_prepared_sql_statements();
    static_thread->enabled = NETDATA_MAIN_THREAD_EXITED;
    nd_log(NDLS_DAEMON, NDLP_DEBUG, "Health thread ended.");
}

void *health_main(void *ptr) {
    worker_register("HEALTH");
    worker_register_job_name(WORKER_HEALTH_JOB_RRD_LOCK, "rrd lock");
    worker_register_job_name(WORKER_HEALTH_JOB_HOST_LOCK, "host lock");
    worker_register_job_name(WORKER_HEALTH_JOB_DB_QUERY, "db lookup");
    worker_register_job_name(WORKER_HEALTH_JOB_CALC_EVAL, "calc eval");
    worker_register_job_name(WORKER_HEALTH_JOB_WARNING_EVAL, "warning eval");
    worker_register_job_name(WORKER_HEALTH_JOB_CRITICAL_EVAL, "critical eval");
    worker_register_job_name(WORKER_HEALTH_JOB_ALARM_LOG_ENTRY, "alert log entry");
    worker_register_job_name(WORKER_HEALTH_JOB_ALARM_LOG_PROCESS, "alert log process");
    worker_register_job_name(WORKER_HEALTH_JOB_ALARM_LOG_QUEUE, "alert log queue");
    worker_register_job_name(WORKER_HEALTH_JOB_WAIT_EXEC, "alert wait exec");
    worker_register_job_name(WORKER_HEALTH_JOB_DELAYED_INIT_RRDSET, "rrdset init");
    worker_register_job_name(WORKER_HEALTH_JOB_DELAYED_INIT_RRDDIM, "rrddim init");

    CLEANUP_FUNCTION_REGISTER(health_main_cleanup) cleanup_ptr = ptr;
    health_event_loop();
    return NULL;
}
