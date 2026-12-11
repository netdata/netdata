// SPDX-License-Identifier: GPL-3.0-or-later

#include "database/rrd.h"
#include "web/api/queries/rrdr.h"
#include "health_prototypes.h"

#ifndef NETDATA_RRDCALC_H
#define NETDATA_RRDCALC_H 1

// calculated variables (defined in health configuration)
// These aggregate time-series data at fixed intervals
// (defined in their update_every member below)
// They increase the overhead of netdata.
//
// These calculations are stored under RRDHOST.
// Then are also linked to RRDSET (of course only when a
// matching chart is found).

typedef enum rrdcalc_status {
    RRDCALC_STATUS_REMOVED       = -2,
    RRDCALC_STATUS_UNDEFINED     = -1,
    RRDCALC_STATUS_UNINITIALIZED =  0,
    RRDCALC_STATUS_CLEAR         =  1,
    RRDCALC_STATUS_RAISED        =  2, // DO NOT CHANGE THESE NUMBERS
    RRDCALC_STATUS_WARNING       =  3, // DO NOT CHANGE THESE NUMBERS
    RRDCALC_STATUS_CRITICAL      =  4, // DO NOT CHANGE THESE NUMBERS
} RRDCALC_STATUS;

typedef enum {
    RRDCALC_FLAG_DB_ERROR                   = (1 << 0),
    RRDCALC_FLAG_DB_NAN                     = (1 << 1),
    // RRDCALC_FLAG_DB_STALE                   = (1 << 2),
    RRDCALC_FLAG_CALC_ERROR                 = (1 << 3),
    RRDCALC_FLAG_WARN_ERROR                 = (1 << 4),
    RRDCALC_FLAG_CRIT_ERROR                 = (1 << 5),
    RRDCALC_FLAG_RUNNABLE                   = (1 << 6),
    RRDCALC_FLAG_DISABLED                   = (1 << 7),
    RRDCALC_FLAG_SILENCED                   = (1 << 8),
    RRDCALC_FLAG_RUN_ONCE                   = (1 << 9),
} RRDCALC_FLAGS;
void rrdcalc_flags_to_json_array(BUFFER *wb, const char *key, RRDCALC_FLAGS flags);

#define RRDCALC_ALL_OPTIONS_EXCLUDING_THE_RRDR_ONES (RRDCALC_OPTION_NO_CLEAR_NOTIFICATION)

typedef struct rrdcalc_runtime_snapshot {
    RRDCALC_STATUS status;
    RRDCALC_FLAGS run_flags;
    NETDATA_DOUBLE value;
    time_t last_updated;
    time_t last_status_change;
    NETDATA_DOUBLE last_status_change_value;
    usec_t global_id;
    nd_uuid_t last_transition_id;
    time_t next_update;
    time_t db_after;
    time_t db_before;
    time_t delay_up_to_timestamp;
    time_t last_repeat;
    int delay_last;
    uint32_t times_repeat;
} RRDCALC_RUNTIME_SNAPSHOT;

// Tracks this alert's membership in host->rrdcalc_by_name. Three states, not a
// bool: an alert that has been unlinked must be distinguishable from one that was
// never linked, otherwise the internal-checks verification cannot tell a
// legitimate in-flight removal from an alert insert() forgot to index.
typedef enum __attribute__((packed)) {
    RRDCALC_NAME_INDEX_NEVER = 0,   // never linked into the index
    RRDCALC_NAME_INDEX_LINKED,      // currently linked
    RRDCALC_NAME_INDEX_UNLINKED,    // was linked, then removed
} RRDCALC_NAME_INDEX_STATE;

struct rrdcalc {
    uint32_t id;                    // the unique id of this alarm
    uint32_t next_event_id;         // the next event id that will be used for this alarm

    STRING *key;                    // the unique key in the host's rrdcalc_root_index
    STRING *chart;                  // the chart id this should be linked to

    struct rrd_alert_config config;

    // ------------------------------------------------------------------------
    // runtime information

    STRING *summary;       // the original summary field before any variable replacement
    STRING *info;          // the original info field before any variable replacement

    RRDCALC_STATUS old_status;      // the old status of the alarm
    RRDCALC_STATUS status;          // the current status of the alarm

    NETDATA_DOUBLE value;           // the current value of the alarm
    NETDATA_DOUBLE old_value;       // the previous value of the alarm
    NETDATA_DOUBLE last_status_change_value; // the value at the last status change

    RRDCALC_FLAGS run_flags;        // check RRDCALC_FLAG_*

    time_t last_updated;            // the last update timestamp of the alarm
    time_t next_update;             // the next update timestamp of the alarm
    time_t last_status_change;      // the timestamp of the last time this alarm changed status
    time_t last_repeat;             // the last time the alarm got repeated
    uint32_t times_repeat;          // number of times the alarm got repeated

    time_t db_after;                // the first timestamp evaluated by the db lookup
    time_t db_before;               // the last timestamp evaluated by the db lookup

    time_t delay_up_to_timestamp;   // the timestamp up to which we should delay notifications
    int delay_up_current;           // the current up notification delay duration
    int delay_down_current;         // the current down notification delay duration
    int delay_last;                 // the last delay we used

    struct {
        RW_SPINLOCK spinlock;
        RRDCALC_RUNTIME_SNAPSHOT state;
    } runtime_snapshot;

    // ------------------------------------------------------------------------
    // the chart this alarm it is linked to

    uint32_t labels_version;
    struct rrdset *rrdset;

    struct rrdcalc *next;
    struct rrdcalc *prev;

    // ------------------------------------------------------------------------
    // host->rrdcalc_by_name list links
    // Distinct from next/prev above, which thread the chart's alert list.

    struct rrdcalc *name_next;
    struct rrdcalc *name_prev;
    RRDCALC_NAME_INDEX_STATE name_index_state;

    // The rrdcalc_root_index item owning this RRDCALC, captured in the insert
    // callback. Readers reaching this alert through the name index acquire a
    // reference on it, which is what keeps the RRDCALC alive for them.
    const DICTIONARY_ITEM *name_item;
};

#define rrdcalc_name(rc) string2str((rc)->config.name)
#define rrdcalc_chart_name(rc) string2str((rc)->chart)
#define rrdcalc_exec(rc) string2str((rc)->config.exec)
#define rrdcalc_recipient(rc) string2str((rc)->config.recipient)
#define rrdcalc_classification(rc) string2str((rc)->config.classification)
#define rrdcalc_component(rc) string2str((rc)->config.component)
#define rrdcalc_type(rc) string2str((rc)->config.type)
#define rrdcalc_source(rc) string2str((rc)->config.source)
#define rrdcalc_units(rc) string2str((rc)->config.units)
#define rrdcalc_dimensions(rc) string2str((rc)->config.dimensions)

#define foreach_rrdcalc_in_rrdhost_write(host, rc) \
    dfe_start_write((host)->rrdcalc_root_index, rc) \

#define foreach_rrdcalc_in_rrdhost_read(host, rc) \
    dfe_start_read((host)->rrdcalc_root_index, rc) \

#define foreach_rrdcalc_in_rrdhost_reentrant(host, rc) \
    dfe_start_reentrant((host)->rrdcalc_root_index, rc)

#define foreach_rrdcalc_in_rrdhost_done(rc) \
    dfe_done(rc)

RRDSET_ACQUIRED *rrdset_acquire(RRDHOST *host, const char *id);
void rrdset_acquired_release(RRDSET_ACQUIRED *rsa);
RRDSET *rrdset_acquired_to_rrdset(RRDSET_ACQUIRED *rsa);

static inline bool rrdcalc_rrdset_read_lock_if_matches(RRDCALC *rc, RRDSET *st) {
    if(unlikely(!st))
        return false;

    rw_spinlock_read_lock(&st->alerts.spinlock);
    // cppcheck-suppress knownConditionTrueFalse
    if(unlikely(rc->rrdset != st)) {
        rw_spinlock_read_unlock(&st->alerts.spinlock);
        return false;
    }

    return true;
}

// rc->rrdset holds no reference on the chart, and this and rrdcalc_rrdset_read_lock_if_matches() dereference it
// (to take its alerts lock) before they can check it. The caller MUST keep the chart alive across the call: either
// run inside a foreach_rrdcalc_in_rrdhost_*() traversal of the chart's host (chart teardown unlinks its alerts under
// the write lock of that index before freeing anything), or hold an acquired reference on the chart.
static inline RRDSET *rrdcalc_rrdset_read_lock(RRDCALC *rc) {
    RRDSET *st = rc->rrdset;
    if(unlikely(!rrdcalc_rrdset_read_lock_if_matches(rc, st)))
        return NULL;

    return st;
}

static inline void rrdcalc_rrdset_read_unlock(RRDSET *st) {
    rw_spinlock_read_unlock(&st->alerts.spinlock);
}

static inline RRDSET_ACQUIRED *rrdcalc_rrdset_acquire_linked(RRDHOST *host, RRDCALC *rc, RRDSET **rrdset) {
    *rrdset = NULL;

    // not rrdset_find_and_acquire(): health is not a reader, and touching last_accessed
    // on every pass keeps obsolete charts with alerts from ever being freed
    RRDSET_ACQUIRED *rsa = rrdset_acquire(host, rrdcalc_chart_name(rc));
    if(unlikely(!rsa))
        return NULL;

    RRDSET *st = rrdset_acquired_to_rrdset(rsa);
    if(unlikely(!st)) {
        dictionary_acquired_item_release(host->rrdset_root_index, (const DICTIONARY_ITEM *)rsa);
        return NULL;
    }

    if(unlikely(!rrdcalc_rrdset_read_lock_if_matches(rc, st))) {
        rrdset_acquired_release(rsa);
        return NULL;
    }

    rrdcalc_rrdset_read_unlock(st);
    *rrdset = st;
    return rsa;
}

#define RRDCALC_HAS_DB_LOOKUP(rc) ((rc)->config.after)

void rrdcalc_update_info_using_rrdset_labels(RRDCALC *rc);

const RRDCALC_ACQUIRED *rrdcalc_from_rrdset_get(RRDSET *st, const char *alert_name);
void rrdcalc_from_rrdset_release(RRDSET *st, const RRDCALC_ACQUIRED *rca);
RRDCALC *rrdcalc_acquired_to_rrdcalc(const RRDCALC_ACQUIRED *rca);

const char *rrdcalc_status2string(RRDCALC_STATUS status);

void rrdcalc_runtime_snapshot_publish(RRDCALC *rc, usec_t global_id, const nd_uuid_t *transition_id);
void rrdcalc_runtime_snapshot_publish_run_flags(RRDCALC *rc);
void rrdcalc_runtime_snapshot_publish_repeat_state(RRDCALC *rc);
void rrdcalc_runtime_snapshot_get(RRDCALC *rc, RRDCALC_RUNTIME_SNAPSHOT *snapshot);
void rrdcalc_runtime_strings_acquire(RRDCALC *rc, STRING **summary, STRING **info);

uint32_t rrdcalc_get_unique_id(RRDHOST *host, STRING *chart, STRING *name, uint32_t *next_event_id, nd_uuid_t *config_hash_id);

static inline int rrdcalc_isrepeating(RRDCALC *rc) {
    if (unlikely(rc->config.warn_repeat_every > 0 || rc->config.crit_repeat_every > 0)) {
        return 1;
    }
    return 0;
}

void rrdcalc_unlink_and_delete_all_rrdset_alerts(RRDSET *st);
void rrdcalc_delete_all(RRDHOST *host);

void rrdcalc_rrdhost_index_init(RRDHOST *host);
void rrdcalc_rrdhost_index_destroy(RRDHOST *host);

// Snapshot the host's alerts whose config.name is `name`, returning how many
// exist. Each returned entry is an ACQUIRED rrdcalc_root_index item that the
// caller MUST release with dictionary_acquired_item_release(); use
// dictionary_acquired_item_value() to reach the RRDCALC.
//
// If the count exceeds dst_size nothing is acquired and nothing is written - the
// caller retries with a larger buffer - so there is never a partial set to
// release.
//
// Alerts being deleted are skipped, so the count can be lower than the number of
// links in the index.
//
// The name-index lock is taken and released inside, deliberately: it must not be
// held while the caller acquires chart locks (see rrdcalc_name_index_del()).
size_t rrdcalc_by_name_snapshot(RRDHOST *host, STRING *name, const DICTIONARY_ITEM **dst, size_t dst_size);

#ifdef NETDATA_INTERNAL_CHECKS
// Verifies that `rc` and the name index agree about `rc`, and fatal()s if they do
// not. `rc` must be alive for the duration of the call (the caller holds a
// reference on it).
void rrdcalc_name_index_verify(RRDHOST *host, RRDCALC *rc);
#endif

void rrdcalc_unlink_and_delete(RRDHOST *host, RRDCALC *rc, bool having_ll_wrlock);

#define RRDCALC_VAR_MAX 100
#define RRDCALC_VAR_FAMILY "${family}"
#define RRDCALC_VAR_LABEL "${label:"
#define RRDCALC_VAR_LABEL_LEN (sizeof(RRDCALC_VAR_LABEL)-1)

typedef enum {
    RRDCALC_DISCONNECT_CHILD,               // a streamed child disconnected; it may come back
    RRDCALC_DISCONNECT_VNODE_PLUGIN_EXIT,   // the plugin collecting a vnode exited; it may come back
    RRDCALC_DISCONNECT_VNODE_STALE,         // a vnode was not seen for its stale_after timeout
} RRDCALC_DISCONNECT_REASON;

// Caller has stopped collection and keeps the host alive until cleanup finishes.
void rrdcalc_host_disconnected(RRDHOST *host, RRDCALC_DISCONNECT_REASON reason);

#endif //NETDATA_RRDCALC_H
