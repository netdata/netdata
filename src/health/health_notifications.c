// SPDX-License-Identifier: GPL-3.0-or-later

#include "health_internals.h"
#include "health-alert-entry.h"
#include "health_event_loop_uv.h"

// the queue of executed alarm notifications that haven't been waited for yet
// Protected by alarm_notifications_spinlock since multiple UV worker threads
// can call enqueue/unlink concurrently via health_send_notification()
static SPINLOCK alarm_notifications_spinlock = SPINLOCK_INITIALIZER;
static ALARM_ENTRY *alarm_notifications_in_progress = NULL;
// Slots reserved or in flight -- NOT the list length. A slot is reserved before the spawn
// and released when the notification is reaped, so between those points this runs ahead of
// alarm_notifications_in_progress. Guarded by alarm_notifications_spinlock.
static size_t alarm_notifications_active = 0;

// Upper bound on notification processes alive at once. A restart-time alert burst would
// otherwise spawn one process per pending transition and exhaust memory or the process
// table. When at the cap, a spawning worker reaps the oldest notification first, which
// bounds the process population without a durable queue or any change to delivery order.
#define HEALTH_MAX_CONCURRENT_NOTIFICATIONS 16

// Serializes only the reap step of the cap gate below, so over-cap workers queue instead of
// all piling onto the same entry. It is not what makes concurrent reaping safe -- that is the
// popen_instance claim in health_alarm_wait_for_execution(). Command formatting, the
// last-executed-event lookup and summary rendering stay parallel across health workers.
static netdata_mutex_t health_notification_reap_mutex;

// how often the notification wait loop wakes up to re-check shutdown and the deadline
#define HEALTH_NOTIFICATION_WAIT_SLICE_MS 1000

struct health_raised_summary {
    RRDHOST *host;
    DICTIONARY *rrdcalc_dict;
    bool populated;

    struct {
        size_t size;
        size_t used;
        const DICTIONARY_ITEM **array;
    } active_alerts;
};

void health_notifications_init(void) {
    if (netdata_mutex_init(&health_notification_reap_mutex) != 0)
        fatal("HEALTH: failed to initialize notification reap mutex");
}

// Wait for the child of an entry whose popen_instance the caller has taken (see health_alarm_wait_for_execution()).
static void health_alarm_reap_claimed(ALARM_ENTRY *ae, POPEN_INSTANCE *pi) {
    // this has to ALWAYS remove the given alarm entry from the queue

    int code = 0;

    bool in_process = atomic_flags_check(&ae->flags, HEALTH_ENTRY_FLAG_EXEC_IN_PROGRESS);
    if (!in_process) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "attempted to wait for the execution of alert that has not an execution in progress");
        code = 128;
        goto cleanup;
    }

    // bound the wait so a hung notification process (seen on Windows, where msys children can
    // wedge during startup) cannot block a health worker - and with it all health
    // evaluation. Each slice is always bounded; the overall wait is bounded only when a non-zero
    // timeout is configured. timeout == 0 means "wait forever" - the loop then breaks only on
    // child exit or shutdown. The deadline is monotonic, so a wall-clock jump cannot extend it.
    int32_t timeout = health_globals.config.notification_execution_timeout_seconds;
    usec_t deadline_ut = now_monotonic_usec() + (usec_t)timeout * USEC_PER_SEC;

    while(true) {
        SPAWN_TIMEDWAIT_RESULT r = spawn_popen_timedwait(pi, HEALTH_NOTIFICATION_WAIT_SLICE_MS, &code);
        if(r == SPAWN_TIMEDWAIT_EXITED)
            break;

        // RUNNING: keep waiting unless we should stop. ERROR: the wait broke and must never be
        // looped on (it would spin forever at timeout == 0), so always fall through to the kill.
        // re-check shutdown every slice, so a slow notification cannot block agent exit.
        bool deadline_reached = (timeout > 0 && now_monotonic_usec() >= deadline_ut);
        if(r == SPAWN_TIMEDWAIT_ERROR || unlikely(health_should_stop()) || deadline_reached) {
            nd_log(NDLS_DAEMON, NDLP_ERR,
                   "HEALTH: alert notification '%s' (pid %d) %s - killing it",
                   ae_name(ae), (int)spawn_popen_pid(pi),
                   (r == SPAWN_TIMEDWAIT_ERROR) ? "could not be waited for (status channel error)"
                                                : "is still running past its execution timeout");

            spawn_popen_kill(pi, 0);
            code = 128;
            break;
        }
    }

cleanup:
    if (in_process)
        unlink_alarm_notify_in_progress(ae);

    // Clearing EXEC_IN_PROGRESS is this function's last access to the entry: retention cleanup, on another thread,
    // may free it as soon as it sees the flag cleared. exec_code is stored before it (release), so a concurrent save
    // sees both or neither.
    __atomic_store_n(&ae->exec_code, code, __ATOMIC_RELAXED);
    if(code != 0)
        atomic_flags_set_and_clear(&ae->flags, HEALTH_ENTRY_FLAG_EXEC_FAILED, HEALTH_ENTRY_FLAG_EXEC_IN_PROGRESS);
    else
        atomic_flags_clear(&ae->flags, HEALTH_ENTRY_FLAG_EXEC_IN_PROGRESS);
}

void health_alarm_wait_for_execution(ALARM_ENTRY *ae) {
    // Claim the reap first. Three reapers can target the same entry: the per-host drain in
    // health_alarm_log_send_notifications(), the shutdown drain, and the concurrency-cap gate --
    // and the gate reaps across hosts, so it can pick an entry another host's worker is already
    // draining. Ownership is decided by atomically taking popen_instance: the winner waits on the
    // child, records the exit code and unlinks; losers return at once, possibly before the winner
    // is done with ae. Without this, two reapers would wait on the same child and unlink the same
    // entry twice. The caller MUST keep ae alive (it is pinned, or the caller owns it).
    POPEN_INSTANCE *pi = __atomic_exchange_n(&ae->popen_instance, NULL, __ATOMIC_ACQ_REL);
    if (pi)
        health_alarm_reap_claimed(ae, pi);
}

// Claim the oldest notification in progress that nobody reaps yet. The claim is taken under the queue lock: a queued
// entry has not been unlinked by its reaper, so EXEC_IN_PROGRESS is still set and nothing can free the entry, and
// once claimed only the claimer can unlink it.
static ALARM_ENTRY *health_alarm_claim_oldest_unsafe(POPEN_INSTANCE **pi) {
    for (ALARM_ENTRY *ae = alarm_notifications_in_progress; ae; ae = ae->next_in_progress) {
        *pi = __atomic_exchange_n(&ae->popen_instance, NULL, __ATOMIC_ACQ_REL);
        if (*pi)
            return ae;
    }
    return NULL;
}

// Called from the health event loop main thread at shutdown.
void wait_for_all_notifications_to_finish_before_allowing_health_to_be_cleaned_up(void) {
    while (true) {
        POPEN_INSTANCE *pi = NULL;

        spinlock_lock(&alarm_notifications_spinlock);
        ALARM_ENTRY *ae = health_alarm_claim_oldest_unsafe(&pi);
        bool empty = !alarm_notifications_in_progress;
        spinlock_unlock(&alarm_notifications_spinlock);

        if (ae)
            health_alarm_reap_claimed(ae, pi);
        else if (empty)
            break;
        else
            sleep_usec(USEC_PER_MS); // a worker is reaping what is left
    }
}

void unlink_alarm_notify_in_progress(ALARM_ENTRY *ae)
{
    spinlock_lock(&alarm_notifications_spinlock);
    fatal_assert(ae->prev_in_progress || ae->next_in_progress);
    DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(alarm_notifications_in_progress, ae, prev_in_progress, next_in_progress);
    if (alarm_notifications_active)
        alarm_notifications_active--;
    spinlock_unlock(&alarm_notifications_spinlock);
}

static inline void enqueue_alarm_notify_in_progress(ALARM_ENTRY *ae)
{
    spinlock_lock(&alarm_notifications_spinlock);
    fatal_assert(!ae->prev_in_progress && !ae->next_in_progress);
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(alarm_notifications_in_progress, ae, prev_in_progress, next_in_progress);
    // no count change here: the slot was already reserved by health_notification_slot_acquire()
    spinlock_unlock(&alarm_notifications_spinlock);
}

// Reserve one of HEALTH_MAX_CONCURRENT_NOTIFICATIONS slots, reaping the oldest in-flight
// notification when the cap is already taken.
//
// The reservation is taken under the same lock that reports the count. Checking the count and
// returning, then spawning later, would let every worker observe the same free slot and each
// spawn -- overshooting the cap by up to one process per health worker.
//
// A reserved slot is released either by unlink_alarm_notify_in_progress() once the
// notification is reaped, or by health_notification_slot_release() if the spawn never
// happened.
//
// Safe to call while holding host->health_log.spinlock as a reader: the reap path takes
// only health_notification_reap_mutex, alarm_notifications_spinlock and the spawn wait --
// never the health-log lock -- so it cannot invert lock order against alert-log cleanup.
static void health_notification_slot_acquire(void) {
    while (true) {
        spinlock_lock(&alarm_notifications_spinlock);
        if (alarm_notifications_active < HEALTH_MAX_CONCURRENT_NOTIFICATIONS) {
            alarm_notifications_active++;
            spinlock_unlock(&alarm_notifications_spinlock);
            return;
        }
        spinlock_unlock(&alarm_notifications_spinlock);

        netdata_mutex_lock(&health_notification_reap_mutex);

        // Re-read under the reap lock: another worker may have released a slot since the
        // check above, in which case there is nothing for us to reap.
        spinlock_lock(&alarm_notifications_spinlock);
        POPEN_INSTANCE *pi = NULL;
        ALARM_ENTRY *oldest = (alarm_notifications_active >= HEALTH_MAX_CONCURRENT_NOTIFICATIONS)
                                  ? health_alarm_claim_oldest_unsafe(&pi)
                                  : NULL;
        spinlock_unlock(&alarm_notifications_spinlock);

        // This waits for the child, unlinks the entry and releases its slot. Correctness against
        // a concurrent reaper comes from the claim, not from this mutex; the mutex only makes
        // over-cap workers reap one at a time.
        if (oldest)
            health_alarm_reap_claimed(oldest, pi);

        netdata_mutex_unlock(&health_notification_reap_mutex);

        if (!oldest) {
            // A slot was released meanwhile, or every slot is taken but there is nothing to claim:
            // the holders are between reserving and spawning, or are already being reaped by
            // their own worker. Yield instead of spinning.
            sleep_usec(USEC_PER_MS);
        }
    }
}

static void health_notification_slot_release(void) {
    spinlock_lock(&alarm_notifications_spinlock);
    if (alarm_notifications_active)
        alarm_notifications_active--;
    spinlock_unlock(&alarm_notifications_spinlock);
}

static bool prepare_command(BUFFER *wb,
                            const char *exec,
                            const char *recipient,
                            const char *registry_hostname,
                            uint32_t unique_id,
                            uint32_t alarm_id,
                            uint32_t alarm_event_id,
                            uint32_t when,
                            const char *alert_name,
                            const char *alert_chart_name,
                            const char *new_status,
                            const char *old_status,
                            NETDATA_DOUBLE new_value,
                            NETDATA_DOUBLE old_value,
                            const char *alert_source,
                            uint32_t duration,
                            uint32_t non_clear_duration,
                            const char *alert_units,
                            const char *alert_info,
                            const char *new_value_string,
                            const char *old_value_string,
                            const char *source,
                            const char *error_msg,
                            int n_warn,
                            int n_crit,
                            const char *warn_alarms,
                            const char *crit_alarms,
                            const char *classification,
                            const char *edit_command,
                            const char *machine_guid,
                            nd_uuid_t *transition_id,
                            const char *summary,
                            const char *context,
                            const char *component,
                            const char *type
) {
    char buf[8192];
    size_t n = sizeof(buf) - 1;

    buffer_strcat(wb, "exec");

    if (!sanitize_command_argument_string(buf, exec, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, recipient, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, registry_hostname, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    buffer_sprintf(wb, " '%u'", unique_id);

    buffer_sprintf(wb, " '%u'", alarm_id);

    buffer_sprintf(wb, " '%u'", alarm_event_id);

    buffer_sprintf(wb, " '%u'", when);

    if (!sanitize_command_argument_string(buf, alert_name, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, alert_chart_name, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, new_status, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, old_status, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    buffer_sprintf(wb, " '" NETDATA_DOUBLE_FORMAT_ZERO "'", new_value);

    buffer_sprintf(wb, " '" NETDATA_DOUBLE_FORMAT_ZERO "'", old_value);

    if (!sanitize_command_argument_string(buf, alert_source, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    buffer_sprintf(wb, " '%u'", duration);

    buffer_sprintf(wb, " '%u'", non_clear_duration);

    if (!sanitize_command_argument_string(buf, alert_units, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, alert_info, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, new_value_string, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, old_value_string, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, source, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, error_msg, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    buffer_sprintf(wb, " '%d'", n_warn);

    buffer_sprintf(wb, " '%d'", n_crit);

    if (!sanitize_command_argument_string(buf, warn_alarms, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, crit_alarms, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, classification, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, edit_command, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, machine_guid, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    char tr_id[UUID_STR_LEN];
    uuid_unparse_lower(*transition_id, tr_id);
    if (!sanitize_command_argument_string(buf, tr_id, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, summary, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, context, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, component, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    if (!sanitize_command_argument_string(buf, type, n))
        return false;
    buffer_sprintf(wb, " '%s'", buf);

    return true;
}

static inline int compare_raised_alerts(const void *a, const void *b) {
    const DICTIONARY_ITEM *item1 = *(const DICTIONARY_ITEM **)a;
    const DICTIONARY_ITEM *item2 = *(const DICTIONARY_ITEM **)b;

    RRDCALC *rc1 = dictionary_acquired_item_value(item1);
    RRDCALC *rc2 = dictionary_acquired_item_value(item2);

    return (rc1->last_status_change < rc2->last_status_change) -
           (rc1->last_status_change > rc2->last_status_change);
}

static void health_raised_summary_add_alert(struct health_raised_summary *hrm, const DICTIONARY_ITEM  *item) {
    if(hrm->active_alerts.used >= hrm->active_alerts.size) {
        if(hrm->active_alerts.size == 0)
            hrm->active_alerts.size = 2;

        hrm->active_alerts.size *= 2;
        hrm->active_alerts.array = reallocz(hrm->active_alerts.array, sizeof(const DICTIONARY_ITEM *) * hrm->active_alerts.size);
    }

    hrm->active_alerts.array[hrm->active_alerts.used++] = dictionary_acquired_item_dup(hrm->rrdcalc_dict, item);
}

void alerts_raised_summary_free(struct health_raised_summary *hrm) {
    for(size_t i = 0; i < hrm->active_alerts.used ;i++)
        dictionary_acquired_item_release(hrm->rrdcalc_dict, hrm->active_alerts.array[i]);

    freez(hrm->active_alerts.array);
    freez(hrm);
}

struct health_raised_summary *alerts_raised_summary_create(RRDHOST *host) {
    struct health_raised_summary *hrm = callocz(1, sizeof(*hrm));
    hrm->rrdcalc_dict = host->rrdcalc_root_index;
    hrm->host = host;
    return hrm;
}

// Builds the sorted list of the host's active alerts, used only to render the
// "other alerts currently raised" section of a notification. It walks every
// alert of the host and sorts the collected ones, so it is built on first use
// rather than once per health iteration - a host with no notification to send
// never pays for it.
//
// It takes the host's alert dictionary read lock, so it MUST NOT be called
// while the health-log lock is held - see the lock-order note in
// health_alarm_log_collect_notifications().
void alerts_raised_summary_populate(struct health_raised_summary *hrm) {
    if(hrm->populated)
        return;
    hrm->populated = true;

    RRDCALC *rc;
    foreach_rrdcalc_in_rrdhost_read(hrm->host, rc) {
        RRDSET *st = rrdcalc_rrdset_read_lock(rc);
        if(unlikely(!st)) continue;
        bool collected = st->last_collected_time.tv_sec;
        rrdcalc_rrdset_read_unlock(st);
        if(unlikely(!collected)) continue;
        health_raised_summary_add_alert(hrm, rc_dfe.item);
    }
    foreach_rrdcalc_in_rrdhost_done(rc);

    if (hrm->active_alerts.used > 1)
        qsort(hrm->active_alerts.array, hrm->active_alerts.used, sizeof(const DICTIONARY_ITEM *), compare_raised_alerts);
}

static size_t
health_raised_summary_entries(struct health_raised_summary *hrm, BUFFER *dst, ALARM_ENTRY *ae, RRDCALC_STATUS status) {
    buffer_flush(dst);

    size_t count = 0;
    for(size_t i = 0; i < hrm->active_alerts.used ;i++) {
        RRDCALC *rc = dictionary_acquired_item_value(hrm->active_alerts.array[i]);
        if(rc->status != status) continue;
        if(rc->id == ae->alarm_id) continue;

        count++;
        if(buffer_strlen(dst)) buffer_putc(dst, ',');
        buffer_sprintf(dst, "%s=%" PRId64, string2str(rc->config.name), (int64_t)rc->last_status_change);
    }

    return count;
}

static const char *health_raised_summary_my_expression_source(struct health_raised_summary *hrm, ALARM_ENTRY *ae) {
    for(size_t i = 0; i < hrm->active_alerts.used ;i++) {
        RRDCALC *rc = dictionary_acquired_item_value(hrm->active_alerts.array[i]);
        if(rc->id != ae->alarm_id) continue;

        if(rc->status == RRDCALC_STATUS_CRITICAL)
            return expression_source(rc->config.critical);
        else
            return expression_source(rc->config.warning);
    }

    return "";
}

static const char *health_raised_summary_my_expression_error(struct health_raised_summary *hrm, ALARM_ENTRY *ae) {
    for(size_t i = 0; i < hrm->active_alerts.used ;i++) {
        RRDCALC *rc = dictionary_acquired_item_value(hrm->active_alerts.array[i]);
        if(rc->id != ae->alarm_id) continue;

        if(rc->status == RRDCALC_STATUS_CRITICAL)
            return expression_error_msg(rc->config.critical);
        else
            return expression_error_msg(rc->config.warning);
    }

    return "";
}

void health_send_notification(RRDHOST *host, ALARM_ENTRY *ae, struct health_raised_summary *hrm, struct health_stmt_set *stmts) {

    // The entry is published in the health log and no health-log lock is held here: other threads set
    // UPDATED (a newer transition) and SAVED (the health event loop) on it concurrently, so every flag change
    // is atomic. The flags tested below are set when the entry is created and never change.
    uint32_t flags = atomic_flags_set(&ae->flags, HEALTH_ENTRY_FLAG_PROCESSED);

    if(unlikely(ae->new_status < RRDCALC_STATUS_CLEAR)) {
        // do not send notifications for internal statuses
        goto done;
    }

    if(unlikely(ae->new_status <= RRDCALC_STATUS_CLEAR && (flags & HEALTH_ENTRY_FLAG_NO_CLEAR_NOTIFICATION))) {
        // do not send notifications for disabled statuses

        nd_log(NDLS_DAEMON, NDLP_DEBUG,
               "[%s]: Health not sending notification for alarm '%s.%s' status %s (it has no-clear-notification enabled)",
               rrdhost_hostname(host), ae_chart_id(ae), ae_name(ae), rrdcalc_status2string(ae->new_status));

        // mark it as run, so that we will send the same alarm if it happens again
        goto done;
    }

    // find the previous notification for the same alarm
    // which we have run the exec script
    // exception: alarms with HEALTH_ENTRY_FLAG_NO_CLEAR_NOTIFICATION set
    RRDCALC_STATUS last_executed_status = -3;
    if(likely(!(flags & HEALTH_ENTRY_FLAG_NO_CLEAR_NOTIFICATION))) {
        int ret = sql_health_get_last_executed_event(host, ae, &last_executed_status, stmts);

        if (likely(ret == 1)) {
            // we have executed this alarm notification in the past
            if(last_executed_status == ae->new_status && !(flags & HEALTH_ENTRY_FLAG_IS_REPEATING)) {
                // don't send the notification for the same status again
                nd_log(NDLS_DAEMON, NDLP_DEBUG,
                       "[%s]: Health not sending again notification for alarm '%s.%s' status %s",
                       rrdhost_hostname(host), ae_chart_id(ae), ae_name(ae),
                       rrdcalc_status2string(ae->new_status));
                goto done;
            }
        }
        else {
            // we have not executed this alarm notification in the past
            // so, don't send CLEAR notifications
            if(unlikely(ae->new_status == RRDCALC_STATUS_CLEAR)) {
                if((!(flags & HEALTH_ENTRY_RUN_ONCE)) || (flags & HEALTH_ENTRY_RUN_ONCE && ae->old_status < RRDCALC_STATUS_RAISED) ) {
                    goto done;
                }
            }
        }
    }

    // Check if alarm notifications are silenced
    if (flags & HEALTH_ENTRY_FLAG_SILENCED) {
        nd_log(NDLS_DAEMON, NDLP_DEBUG,
               "[%s]: Health not sending notification for alarm '%s.%s' status %s "
               "(command API has disabled notifications)",
               rrdhost_hostname(host), ae_chart_id(ae), ae_name(ae), rrdcalc_status2string(ae->new_status));
        goto done;
    }

    nd_log(NDLS_DAEMON, NDLP_DEBUG,
           "[%s]: Sending notification for alarm '%s.%s' status %s.",
           rrdhost_hostname(host), ae_chart_id(ae), ae_name(ae), rrdcalc_status2string(ae->new_status));

    const char *exec      = (ae->exec)      ? ae_exec(ae)      : string2str(host->health.default_exec);
    const char *recipient = (ae->recipient) ? ae_recipient(ae) : string2str(host->health.default_recipient);

    char *edit_command = ae->source ? health_edit_command_from_source(ae_source(ae)) : strdupz("UNKNOWN=0=UNKNOWN");

    // Built here, past every bail-out above, so it costs nothing unless a
    // notification is actually rendered. Idempotent across repeated calls.
    // It walks the alert dictionary, so no health-log lock may be held here
    // (see health_alarm_log_collect_notifications()).
    alerts_raised_summary_populate(hrm);

    BUFFER *warn_alarms = buffer_create(1024, &netdata_buffers_statistics.buffers_health);
    BUFFER *crit_alarms = buffer_create(1024, &netdata_buffers_statistics.buffers_health);

    size_t n_warn = health_raised_summary_entries(hrm, warn_alarms, ae, RRDCALC_STATUS_WARNING);
    size_t n_crit = health_raised_summary_entries(hrm, crit_alarms, ae, RRDCALC_STATUS_CRITICAL);

    BUFFER *wb = buffer_create(8192, &netdata_buffers_statistics.buffers_health);
    bool ok = prepare_command(wb,
                              exec,
                              recipient,
                              rrdhost_registry_hostname(host),
                              ae->unique_id,
                              ae->alarm_id,
                              ae->alarm_event_id,
                              (unsigned long)ae->when,
                              ae_name(ae),
                              ae->chart?ae_chart_id(ae):"NOCHART",
                              rrdcalc_status2string(ae->new_status),
                              rrdcalc_status2string(ae->old_status),
                              ae->new_value,
                              ae->old_value,
                              ae->source?ae_source(ae):"UNKNOWN",
                              nd_duration_to_uint32_saturating(ae->duration),
                              nd_duration_to_uint32_saturating(
                                  (flags & HEALTH_ENTRY_FLAG_IS_REPEATING && ae->new_status >= RRDCALC_STATUS_WARNING) ?
                                      ae->duration : ae->non_clear_duration),
                              ae_units(ae),
                              ae_info(ae),
                              ae_new_value_string(ae),
                              ae_old_value_string(ae),
                              health_raised_summary_my_expression_source(hrm, ae),
                              health_raised_summary_my_expression_error(hrm, ae),
                              n_warn,
                              n_crit,
                              buffer_tostring(warn_alarms),
                              buffer_tostring(crit_alarms),
                              ae->classification?ae_classification(ae):"Unknown",
                              edit_command,
                              host->machine_guid,
                              &ae->transition_id,
                              host->health.use_summary_for_notifications && ae->summary?ae_summary(ae):ae_name(ae),
                              string2str(ae->chart_context),
                              string2str(ae->component),
                              string2str(ae->type)
    );

    const char *command_to_run = buffer_tostring(wb);
    if (ok) {
        __atomic_store_n(&ae->exec_run_timestamp, now_realtime_sec(), __ATOMIC_RELAXED);
        atomic_flags_set(&ae->flags, HEALTH_ENTRY_FLAG_EXEC_RUN);

        // reserve a slot first, so the number of notification processes alive at once stays
        // bounded even when several workers reach this point together
        health_notification_slot_acquire();

        ae->popen_instance = spawn_popen_run(command_to_run);
        if(ae->popen_instance) {
            atomic_flags_set(&ae->flags, HEALTH_ENTRY_FLAG_EXEC_IN_PROGRESS);
            enqueue_alarm_notify_in_progress(ae);
        }
        else {
            health_notification_slot_release();
            netdata_log_error("Failed to execute alarm notification");
        }

        health_alarm_log_save(host, ae, false, stmts);
    }
    else
        netdata_log_error("Failed to format command arguments");

    buffer_free(warn_alarms);
    buffer_free(crit_alarms);
    buffer_free(wb);
    freez(edit_command);

    return; //health_alarm_wait_for_execution
done:
    health_alarm_log_save(host, ae, false, stmts);
}

// The entries due for a notification, collected under the health-log lock and sent after it is released.
// Each health worker runs the notification pass of one host at a time, so one buffer per thread is reused.
static __thread struct {
    ALARM_ENTRY **array;
    size_t size;
    size_t used;
    uint32_t first_waiting;
    bool collected;
} health_due_notifications = { 0 };

// Collect the entries due for a notification; health_alarm_log_send_notifications() sends them.
//
// Sending a notification queries and writes SQLite and spawns a process, which can take seconds per entry on slow
// storage. None of that runs under the health-log lock: chart alert teardown waits for its write lock while it holds
// the chart and alert dictionary write locks,
//   rrdcalc_unlink_and_delete_all_rrdset_alerts()  [alert dict write]
//     -> rrdcalc_unlink_and_delete()
//       -> rrdcalc_unlink_from_rrdset()
//         -> health_alarm_log_add_entry()          [health log write]
// and everything that walks charts or alerts would queue behind it. Building the raised summary under the health-log
// lock would also invert that lock order.
//
// So the due entries are collected under the read lock, and each is pinned with pending_save_count: retention cleanup
// skips pinned entries, and freeing a pinned entry is deferred to the health event loop until the count drops to zero.
// The pin is taken while the lock still protects the pointer, and dropped after the entry's last use.
//
// An entry that a newer transition marks UPDATED is not collected, and that newer transition is notified instead.
// Once collected, it is sent even if it is superseded before it is sent. The health loop collects right after it
// walks the alerts, before it saves the transitions it created: chart removal, no longer blocked by those saves, would
// otherwise supersede the alerts that just fired before they are notified.
void health_alarm_log_collect_notifications(RRDHOST *host) {
    time_t now = now_realtime_sec();

    internal_fatal(health_due_notifications.collected, "HEALTH: notifications collected twice");
    health_due_notifications.used = 0;
    health_due_notifications.collected = true;

    rw_spinlock_read_lock(&host->health_log.spinlock);

    uint32_t first_waiting = (host->health_log.alarms)?host->health_log.alarms->unique_id:0;

    for(ALARM_ENTRY *ae = host->health_log.alarms; ae && ae->unique_id >= host->health_last_processed_id; ae = ae->next) {
        if(unlikely(!atomic_flags_check(&ae->flags, HEALTH_ENTRY_FLAG_PROCESSED | HEALTH_ENTRY_FLAG_UPDATED))) {
            if(unlikely(ae->unique_id < first_waiting))
                first_waiting = ae->unique_id;

            if(likely(now >= ae->delay_up_to_timestamp)) {
                if(unlikely(health_due_notifications.used == health_due_notifications.size)) {
                    health_due_notifications.size = health_due_notifications.size ? health_due_notifications.size * 2 : 64;
                    health_due_notifications.array = reallocz(
                        health_due_notifications.array, health_due_notifications.size * sizeof(ALARM_ENTRY *));
                }

                __atomic_add_fetch(&ae->pending_save_count, 1, __ATOMIC_RELAXED);
                health_due_notifications.array[health_due_notifications.used++] = ae;
            }
        }
    }

    rw_spinlock_read_unlock(&host->health_log.spinlock);

    health_due_notifications.first_waiting = first_waiting;
}

bool health_alarm_log_notifications_collected(void) {
    return health_due_notifications.collected;
}

static void health_alarm_log_unpin_collected(RRDHOST *host, struct health_raised_summary *hrm, struct health_stmt_set *stmts) {
    for(size_t i = 0; i < health_due_notifications.used; i++) {
        ALARM_ENTRY *ae = health_due_notifications.array[i];

        if(hrm)
            health_send_notification(host, ae, hrm, stmts);

        // release: this entry's last use above happens before whoever frees it sees the pin drop
        __atomic_sub_fetch(&ae->pending_save_count, 1, __ATOMIC_RELEASE);
    }

    health_due_notifications.used = 0;
    health_due_notifications.collected = false;
}

// Drop the collected entries without sending them (shutdown, or the host stopped running health). They were not
// marked PROCESSED, and the watermark is not advanced, so a later pass finds them again.
void health_alarm_log_discard_notifications(void) {
    health_alarm_log_unpin_collected(NULL, NULL, NULL);
}

// Send the collected entries, then free the log entries nothing needs any more.
void health_alarm_log_send_notifications(RRDHOST *host, struct health_raised_summary *hrm, struct health_stmt_set *stmts) {
    uint32_t first_waiting = health_due_notifications.first_waiting;
    health_alarm_log_unpin_collected(host, hrm, stmts);

    // remember this for the next iteration
    host->health_last_processed_id = first_waiting;

    // Drain this host's in-flight notifications before returning.
    // Each worker reaps its own notifications so the event loop never has to
    // barrier globally to protect health log cleanup from in-flight execs.
    // Collect under read-lock to avoid holding it across spawn_popen_wait().
    {
        ALARM_ENTRY **waiters = NULL;
        size_t waiter_count = 0, waiter_cap = 0;

        rw_spinlock_read_lock(&host->health_log.spinlock);
        for (ALARM_ENTRY *w = host->health_log.alarms; w; w = w->next) {
            if (!atomic_flags_check(&w->flags, HEALTH_ENTRY_FLAG_EXEC_IN_PROGRESS))
                continue;

            if (waiter_count == waiter_cap) {
                waiter_cap = waiter_cap ? waiter_cap * 2 : 16;
                waiters = reallocz(waiters, waiter_cap * sizeof(*waiters));
            }
            // pinned: another worker at the notification cap can reap it, and then it could be freed
            __atomic_add_fetch(&w->pending_save_count, 1, __ATOMIC_RELAXED);
            waiters[waiter_count++] = w;
        }
        rw_spinlock_read_unlock(&host->health_log.spinlock);

        for (size_t i = 0; i < waiter_count; i++) {
            health_alarm_wait_for_execution(waiters[i]);
            __atomic_sub_fetch(&waiters[i]->pending_save_count, 1, __ATOMIC_RELEASE);
        }

        freez(waiters);
    }

    //delete those that are updated, no in progress execution, and is not repeating
    rw_spinlock_write_lock(&host->health_log.spinlock);

    ALARM_ENTRY *ae = host->health_log.alarms;
    while(ae) {
        ALARM_ENTRY *next = ae->next; // set it here, for the next iteration

        uint32_t flags = atomic_flags_get(&ae->flags);
        if((likely(!(flags & HEALTH_ENTRY_FLAG_IS_REPEATING)) &&
             (flags & HEALTH_ENTRY_FLAG_UPDATED) &&
             (flags & HEALTH_ENTRY_FLAG_SAVED) &&
             !(flags & HEALTH_ENTRY_FLAG_EXEC_IN_PROGRESS))
            ||
            ((ae->new_status == RRDCALC_STATUS_REMOVED) &&
             (flags & HEALTH_ENTRY_FLAG_SAVED) &&
             (nd_time_t_add_compare(ae->when, 86400, now_realtime_sec()) < 0)))
        {
            DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(host->health_log.alarms, ae, prev, next);
            health_alarm_log_free_one_nochecks_nounlink(ae);
        }

        ae = next;
    }

    rw_spinlock_write_unlock(&host->health_log.spinlock);
}
