// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PLUGINSD_INTERNALS_H
#define NETDATA_PLUGINSD_INTERNALS_H

#include "pluginsd_parser.h"
#include "pluginsd_functions.h"
#include "pluginsd_dyncfg.h"
#include "pluginsd_replication.h"
#include "pluginsd_chart_owners.h"
#include "database/rrdset-pluginsd-array.h"
#include "database/rrddim-collection.h"

#define SERVING_STREAMING(parser) ((parser)->repertoire == PARSER_INIT_STREAMING)
#define SERVING_PLUGINSD(parser) ((parser)->repertoire == PARSER_INIT_PLUGINSD)

PARSER_RC PLUGINSD_PROTOCOL_ERROR(const char *keyword, const char *msg);

ssize_t send_to_plugin(const char *txt, PARSER *parser, STREAM_TRAFFIC_TYPE type);

static ALWAYS_INLINE RRDHOST *pluginsd_require_scope_host(PARSER *parser, const char *cmd) {
    RRDHOST *host = parser->user.host;

    if(unlikely(!host))
        netdata_log_error("PLUGINSD: command %s requires a host, but is not set.", cmd);

    return host;
}

static ALWAYS_INLINE RRDSET *pluginsd_require_scope_chart(PARSER *parser, const char *cmd, const char *parent_cmd) {
    RRDSET *st = parser->user.st;

    if(unlikely(!st))
        netdata_log_error("PLUGINSD: command %s requires a chart defined via command %s, but is not set.", cmd, parent_cmd);

    return st;
}

static inline RRDSET *pluginsd_get_scope_chart(PARSER *parser) {
    return parser->user.st;
}

static inline void rrdset_data_collection_lock_with_trace(PARSER *parser, const char *func) {
    if(parser->user.st && !parser->user.v2.locked_data_collection) {
        spinlock_lock_with_trace(&parser->user.st->data_collection_lock, func);
        parser->user.v2.locked_data_collection = true;
    }
}

static inline bool rrdset_data_collection_unlock_with_trace(PARSER *parser, const char *func) {
    if(parser->user.st && parser->user.v2.locked_data_collection) {
        spinlock_unlock_with_trace(&parser->user.st->data_collection_lock, func);
        parser->user.v2.locked_data_collection = false;
        return true;
    }

    return false;
}

#define rrdset_data_collection_lock(parser) rrdset_data_collection_lock_with_trace(parser, __FUNCTION__)
#define rrdset_data_collection_unlock(parser) rrdset_data_collection_unlock_with_trace(parser, __FUNCTION__)

static ALWAYS_INLINE void rrdset_previous_scope_chart_unlock(PARSER *parser, const char *keyword, bool stale) {
    if(unlikely(rrdset_data_collection_unlock(parser))) {
        if(stale)
            netdata_log_error("PLUGINSD: 'host:%s/chart:%s/' stale data collection lock found during %s; it has been unlocked",
                              rrdhost_hostname(parser->user.st->rrdhost),
                              rrdset_id(parser->user.st),
                              keyword);
    }

    if(unlikely(parser->user.v2.ml_locked)) {
        ml_chart_update_end(parser->user.st);
        parser->user.v2.ml_locked = false;

        if(stale)
            netdata_log_error("PLUGINSD: 'host:%s/chart:%s/' stale ML lock found during %s, it has been unlocked",
                              rrdhost_hostname(parser->user.st->rrdhost),
                              rrdset_id(parser->user.st),
                              keyword);
    }
}

static inline void pluginsd_reset_collected_dimension(RRDDIM *rd) {
    rd->collector.calculated_value = 0;
    if(rrddim_is_float(rd))
        rrddim_set_collected_float(rd, 0.0);
    else
        rrddim_set_collected_int(rd, 0);
    rrddim_clear_updated(rd);
}

// clear the per-update state SET2 leaves on the chart's dimensions
static inline void pluginsd_reset_collected_dimensions(RRDSET *st, bool use_slots) {
    if(use_slots) {
        // the collector still owns the chart and its slot array
        PRD_ARRAY *prd_arr = prd_array_get_unsafe(&st->pluginsd.prd_array);

        if(likely(st->pluginsd.dims_with_slots && prd_arr && prd_arr->size)) {
            for(size_t i = 0; i < prd_arr->size; i++) {
                RRDDIM *rd = prd_arr->entries[i].rd;
                if(rd)
                    pluginsd_reset_collected_dimension(rd);
            }
            return;
        }
    }

    RRDDIM *rd;
    rrddim_foreach_read(rd, st) {
        pluginsd_reset_collected_dimension(rd);
    }
    rrddim_foreach_done(rd);
}

static inline void pluginsd_clear_scope_chart(PARSER *parser, const char *keyword, RRDSET *preserve_collector_tid) {
    // only BEGIN2 locks data collection, and END2 or the unlock below clears it
    bool begin2_open = parser->user.v2.locked_data_collection;
    rrdset_previous_scope_chart_unlock(parser, keyword, true);

    RRDSET *st = parser->user.st;

    // A BEGIN2 left without END2 keeps its chart's stream buffer checked out. Send it upstream while that
    // chart is still the scope: on a relaying parent it is the host's commit buffer, so a v1 END would
    // fatal() acquiring it again in rrdset_timed_done(). Every BEGIN2 ends the previous scope here first,
    // so each BEGIN2 starts a new buffer.
    if(unlikely(parser->user.v2.stream_buffer.wb) && st)
        stream_send_rrdset_metrics_finished(&parser->user.v2.stream_buffer, st);

    // without END2 the dimensions SET2 updated stay marked as updated, so a following v1 update of this chart
    // would collect and send them again
    if(unlikely(begin2_open) && st)
        pluginsd_reset_collected_dimensions(st, false);

    // An obsolete chart must not leave the scope holding cached dimension references: the reaper frees
    // a dimension only when nobody else references it, and an obsolete chart that is not scoped again
    // gets its cache released only when the child reconnects - so it would be kept for as long as the
    // child stays connected. Marking a chart obsolete unslots it, but a later scope can repopulate the
    // cache without reviving the chart (a replication RBEGIN/RSET/REND for a chart the child has already
    // obsoleted), and pluginsd_set_scope_chart() resets cleanup_slots.
    if(st && (parser->user.cleanup_slots || rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE)))
        rrdset_pluginsd_receive_unslot(st);

    // Clear collector ownership when scope ends, except when explicitly preserving
    // it for the currently active chart during same-chart re-scope.
    //
    // Safety note:
    // - Full cleanup (rrdset_pluginsd_receive_unslot_and_cleanup) runs on finalized/teardown paths.
    // - Host teardown stops the receiver thread before slot/index cleanup.
    // - During active parser execution, unslot paths are collector-aware and skip when another
    //   collector tid is active.
    // Therefore, eager clear here is an ownership handoff between protocol scopes, not a signal
    // that teardown cleanup may run concurrently with an active collector loop.
    // Clear collector ownership only if we are the recorded owner (or no owner exists).
    // If another thread owns this chart, keep its ownership intact and report it.
    if(st && st != preserve_collector_tid) {
        pid_t owner_tid = __atomic_load_n(&st->pluginsd.collector_tid, __ATOMIC_ACQUIRE);
        pid_t self_tid = gettid_cached();

        if(owner_tid == 0 || owner_tid == self_tid)
            __atomic_store_n(&st->pluginsd.collector_tid, 0, __ATOMIC_RELEASE);
        else {
            netdata_log_error(
                    "PLUGINSD: attempted to clear collector_tid %d for 'host:%s/chart:%s/' "
                    "from non-owner thread %d during %s",
                    (int)owner_tid,
                    rrdhost_hostname(st->rrdhost),
                    rrdset_id(st),
                    (int)self_tid,
                    keyword);
        }
    }

    // The unslot above may have released the last references that kept the reaper away from an obsolete chart,
    // and the caller may still use the chart (END, REPLAY_END): keep its reference until the keyword returns.
    if(parser->user.st_ref.scope) {
        // one keyword ends at most one scope
        internal_error(parser->user.st_ref.released, "PLUGINSD: a second scope ended during %s", keyword);
        rrdset_acquired_release(parser->user.st_ref.released);
        parser->user.st_ref.released = parser->user.st_ref.scope;
        parser->user.st_ref.scope = NULL;
    }

    // last, because from here on another plugin can define the chart
    if(unlikely(parser->user.chart_owner.retire) && st && st != preserve_collector_tid)
        pluginsd_chart_owner_release(parser, st->rrdhost, rrdset_id(st));

    parser->user.chart_owner.retire = false;
    parser->user.chart_owner.skip = false;
    parser->user.st = NULL;
    parser->user.cleanup_slots = false;
    parser->user.clabel_count = 0;
    parser->user.clabel_changed = false;
}

// The scope is a chart that another plugin collects: the lines of this plugin for it are ignored, until its next scope.
static inline void pluginsd_skip_scope_chart(PARSER *parser, const char *keyword) {
    pluginsd_clear_scope_chart(parser, keyword, NULL);
    parser->user.chart_owner.skip = true;
}

// Makes host the host the plugin collects into (parser->user.host). Every switch of the selected host
// goes through here.
//
// The selected host is used by every later CHART/BEGIN/SET until the plugin selects another one, so
// the parser holds a pin on it (see metadata_lifetime_lock) for as long as it is selected: a removal
// (`netdatacli remove-stale-node`, the reaper) refuses it as busy until the plugin switches away from
// it or exits - even when it is offline, e.g. another plugin that also fed it stopped. A parser holds
// at most one pin: this one.
//
// pinned: the caller pinned host (under the rrd lock) and hands the pin over. It is false for
// localhost, which is not removed while collectors run, and for NULL, which ends the selection.
// The chart scope and the chart references belong to the previous host, so they are cleared and released
// before that host's pin is released: releasing a chart reference uses its host. Re-selecting the same host is fine: the new pin is held before the old one is released.
static inline void pluginsd_select_host(PARSER *parser, RRDHOST *host, bool pinned, const char *keyword) {
    RRDHOST *old_pin = parser->user.host_pin;

    pluginsd_clear_scope_chart(parser, keyword, NULL);

    // the ended scope's reference would otherwise be released when the keyword returns, after the pin
    pluginsd_keyword_chart_refs_release(parser);

    parser->user.host = host;
    parser->user.host_pin = pinned ? host : NULL;

    if(old_pin)
        rrdhost_pin_release(old_pin);
}

// Revive an obsolete scope chart that is collected again. The scope holds a reference to it, so the reaper holds
// destroy_lock only while it checks the chart - wait for it. Unless the reaper committed to freeing the chart before
// that reference was taken: then destroy_lock is released only when the chart is freed, which our reference prevents.
// The scope ends and false is returned; the caller fails the keyword, so the connection restarts and the chart is
// defined again.
static ALWAYS_INLINE bool pluginsd_revive_scope_chart(PARSER *parser, RRDSET *st, const char *keyword) {
    if(likely(!rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE)))
        return true;

    if(likely(parser->user.st_ref.scope)) {
        while(!spinlock_trylock(&st->destroy_lock)) {
            if(unlikely(rrdset_flag_check(st, RRDSET_FLAG_DELETE_COMMITTED))) {
                nd_log(NDLS_DAEMON, NDLP_ERR,
                       "PLUGINSD: 'host:%s/chart:%s' is being deleted while %s collects it.",
                       rrdhost_hostname(st->rrdhost), rrdset_id(st), keyword);

                // BEGIN2 may have ended the previous scope already; it does not use that chart again
                pluginsd_keyword_chart_refs_release(parser);

                // end the scope while our reference still keeps the chart
                pluginsd_clear_scope_chart(parser, keyword, NULL);
                pluginsd_keyword_chart_refs_release(parser);
                return false;
            }

            tinysleep();
        }
    }
    else if(!spinlock_trylock(&st->destroy_lock))
        fatal("PLUGINSD: chart '%s' of host '%s' is being collected while is being destroyed.",
              rrdset_id(st), rrdhost_hostname(st->rrdhost));

    rrdset_isnot_obsolete___safe_from_collector_thread(st);
    spinlock_unlock(&st->destroy_lock);

    // the reaper frees only obsolete charts
    rrdset_acquired_release(parser->user.st_ref.scope);
    parser->user.st_ref.scope = NULL;
    return true;
}

static ALWAYS_INLINE bool pluginsd_set_scope_chart(PARSER *parser, RRDSET *st, const char *keyword) {
    RRDSET *old_st = parser->user.st;
    pid_t old_collector_tid = (old_st) ? __atomic_load_n(&old_st->pluginsd.collector_tid, __ATOMIC_ACQUIRE) : 0;
    pid_t my_collector_tid = gettid_cached();

    if(unlikely(old_collector_tid)) {
        if(old_collector_tid != my_collector_tid) {
            nd_log_limit_static_global_var(erl, 1, 0);
            nd_log_limit(&erl, NDLS_COLLECTORS, NDLP_WARNING,
                         "PLUGINSD: keyword %s: 'host:%s/chart:%s' is collected twice (my tid %d, other collector tid %d)",
                         keyword ? keyword : "UNKNOWN",
                         rrdhost_hostname(st->rrdhost), rrdset_id(st),
                         my_collector_tid, old_collector_tid);

            return false;
        }
        // Don't clear collector_tid here - we still need to access old_st in pluginsd_clear_scope_chart
    }

    // Set new chart's collector_tid before any access
    __atomic_store_n(&st->pluginsd.collector_tid, my_collector_tid, __ATOMIC_RELEASE);

    // The reference that keeps the new scope chart alive while it is obsolete: the one its lookup took,
    // or, when the current scope chart is scoped again, the one its scope holds.
    RRDSET_ACQUIRED *sta = NULL;
    if(parser->user.st_ref.lookup && rrdset_acquired_to_rrdset(parser->user.st_ref.lookup) == st) {
        sta = parser->user.st_ref.lookup;
        parser->user.st_ref.lookup = NULL;
    }
    else if(old_st == st) {
        sta = parser->user.st_ref.scope;
        parser->user.st_ref.scope = NULL;
    }

    // Access old_st's array in pluginsd_clear_scope_chart while old_st->pluginsd.collector_tid is still set.
    // Preserve the new chart tid for the old_st == st re-scope case.
    pluginsd_clear_scope_chart(parser, keyword, st);

    __atomic_store_n(&st->pluginsd.pos, 0, __ATOMIC_RELAXED);
    parser->user.st_ref.scope = sta;
    parser->user.st = st;
    parser->user.chart_owner.retire = SERVING_PLUGINSD(parser) && rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE);
    parser->user.cleanup_slots = false;
    parser->user.clabel_count = 0;
    parser->user.clabel_changed = false;

    return true;
}

static inline void pluginsd_rrddim_put_to_slot(PARSER *parser, RRDSET *st, RRDDIM *rd, ssize_t slot, bool obsolete)  {
    // Determine the required array size
    size_t wanted_size;

    if(slot >= 1) {
        st->pluginsd.dims_with_slots = true;
        wanted_size = (size_t)slot;
    }
    else {
        st->pluginsd.dims_with_slots = false;
        wanted_size = dictionary_entries(st->rrddim_root_index);
    }

    // Get current array (if any) to check size
    // Note: We're the collector thread with collector_tid set, so the array won't be freed under us
    PRD_ARRAY *current_arr = prd_array_get_unsafe(&st->pluginsd.prd_array);
    size_t current_size = current_arr ? current_arr->size : 0;

    // Check if we need to grow the array
    if(wanted_size > current_size) {
        // Pre-allocate outside the spinlock to keep critical section short.
        PRD_ARRAY *new_arr = prd_array_create(wanted_size);

        // Serialize grow transfer with unslot/cleanup detach paths.
        spinlock_lock(&st->pluginsd.spinlock);

        current_arr = prd_array_get_unsafe(&st->pluginsd.prd_array);
        current_size = current_arr ? current_arr->size : 0;

        // Re-check under lock in case another path changed the array.
        if(wanted_size > current_size) {
            // Copy existing entries from old array (if any) and transfer ownership
            // to the new array by nulling old pointers.
            if(current_arr) {
                memcpy(new_arr->entries, current_arr->entries, current_size * sizeof(struct pluginsd_rrddim));
                for(size_t i = 0; i < current_size; i++) {
                    current_arr->entries[i].rda = NULL;
                    current_arr->entries[i].rd = NULL;
                    current_arr->entries[i].id = NULL;
                }
            }

            // Initialize the new slots (callocz already zeroed them, but be explicit)
            for(size_t i = current_size; i < wanted_size; i++) {
                new_arr->entries[i].rda = NULL;
                new_arr->entries[i].rd = NULL;
                new_arr->entries[i].id = NULL;
            }

            // Atomically replace the old array with the new one
            PRD_ARRAY *old_arr = prd_array_replace(&st->pluginsd.prd_array, new_arr);

            // Release the old array if there was one.
            if(old_arr) {
                // Release the old array - it will be freed when refcount reaches 0
                prd_array_release(old_arr);
            }

            // Update our local pointer to the new array
            current_arr = new_arr;
            new_arr = NULL;
        }
        else {
            current_arr = prd_array_get_unsafe(&st->pluginsd.prd_array);
        }

        spinlock_unlock(&st->pluginsd.spinlock);

        // Another path already satisfied growth while we were waiting for the lock.
        if(new_arr)
            prd_array_release(new_arr);
    }

    // Now update the slot entry if we're using slots
    if(st->pluginsd.dims_with_slots && current_arr && slot >= 1 && (size_t)slot <= current_arr->size) {
        struct pluginsd_rrddim *prd = &current_arr->entries[slot - 1];

        if(prd->rd != rd) {
            // Release old reference if any
            if(prd->rda)
                rrddim_acquired_release(prd->rda);

            prd->rda = rrddim_find_and_acquire(st, string2str(rd->id), true);
            if(unlikely(!prd->rda)) {
                prd->rd = NULL;
                prd->id = NULL;
                netdata_log_error("PLUGINSD: failed to refresh slot cache for 'host:%s/chart:%s/dim:%s' (slot %zd)",
                                  rrdhost_hostname(st->rrdhost), rrdset_id(st), string2str(rd->id), slot);
                return;
            }
            else {
                prd->rd = rrddim_acquired_to_rrddim(prd->rda);
                prd->id = string2str(prd->rd->id);
            }
        }

        if(obsolete)
            parser->user.cleanup_slots = true;
    }
}

static ALWAYS_INLINE RRDDIM *pluginsd_acquire_dimension(RRDHOST *host, RRDSET *st, const char *dimension, ssize_t slot, const char *cmd) {
    if (unlikely(!dimension || !*dimension)) {
        netdata_log_error("PLUGINSD: 'host:%s/chart:%s' got a %s, without a dimension.",
                          rrdhost_hostname(host), rrdset_id(st), cmd);
        return NULL;
    }

    // Get the array - we're protected by collector_tid being set, so it won't be freed
    PRD_ARRAY *arr = prd_array_get_unsafe(&st->pluginsd.prd_array);

    if (unlikely(!arr || !arr->size)) {
        netdata_log_error("PLUGINSD: 'host:%s/chart:%s' got a %s, but the chart has no dimensions.",
                          rrdhost_hostname(host), rrdset_id(st), cmd);
        return NULL;
    }

    size_t prd_size = arr->size;
    struct pluginsd_rrddim *prd;
    RRDDIM *rd;

    if(likely(st->pluginsd.dims_with_slots)) {
        // caching with slots

        if(unlikely(slot < 1 || slot > (ssize_t)prd_size)) {
            netdata_log_error("PLUGINSD: 'host:%s/chart:%s' got a %s with slot %zd, but slots in the range [1 - %zu] are expected.",
                              rrdhost_hostname(host), rrdset_id(st), cmd, slot, prd_size);
            return NULL;
        }

        prd = &arr->entries[slot - 1];

        rd = prd->rd;
        if(likely(rd)) {
#ifdef NETDATA_INTERNAL_CHECKS
            if(!prd->id || strcmp(prd->id, dimension) != 0) {
                ssize_t t;
                for(t = 0; t < (ssize_t)prd_size ;t++) {
                    if (arr->entries[t].id && strcmp(arr->entries[t].id, dimension) == 0)
                        break;
                }
                if(t >= (ssize_t)prd_size)
                    t = -1;

                internal_fatal(true,
                               "PLUGINSD: expected to find dimension '%s' on slot %zd, but found '%s', "
                               "the right slot is %zd",
                               dimension, slot, prd->id ? prd->id : "(null)", t);
            }
#endif
            return rd;
        }
    }
    else {
        // caching without slots

        uint32_t pos = __atomic_load_n(&st->pluginsd.pos, __ATOMIC_RELAXED);
        if(unlikely(pos >= prd_size))
            pos = 0;

        __atomic_store_n(&st->pluginsd.pos, pos + 1, __ATOMIC_RELAXED);
        prd = &arr->entries[pos];

        rd = prd->rd;
        if(likely(rd)) {
            const char *id = prd->id;

            if(id && *id && strcmp(id, dimension) == 0) {
                // we found it cached
                return rd;
            }
            else {
                // the cached one is not good for us
                rrddim_acquired_release(prd->rda);
                prd->rda = NULL;
                prd->rd = NULL;
                prd->id = NULL;
            }
        }
    }

    // we need to find the dimension and set it to prd

    RRDDIM_ACQUIRED *rda = rrddim_find_and_acquire(st, dimension, true);
    if (unlikely(!rda)) {
        netdata_log_error("PLUGINSD: 'host:%s/chart:%s/dim:%s' got a %s but dimension does not exist.",
                          rrdhost_hostname(host), rrdset_id(st), dimension, cmd);

        return NULL;
    }

    prd->rda = rda;
    prd->rd = rd = rrddim_acquired_to_rrddim(rda);
    prd->id = string2str(rd->id);

    return rd;
}

// The reaper can free an obsolete chart, so the lookup keeps a reference to it for pluginsd_set_scope_chart().
static inline RRDSET *pluginsd_find_chart(PARSER *parser, RRDHOST *host, const char *chart, const char *cmd) {
    if (unlikely(!chart || !*chart)) {
        netdata_log_error("PLUGINSD: 'host:%s' got a %s without a chart id.",
                          rrdhost_hostname(host), cmd);
        return NULL;
    }

    RRDSET_ACQUIRED *sta = rrdset_find_and_acquire(host, chart, true);
    if (unlikely(!sta)) {
        netdata_log_error("PLUGINSD: 'host:%s/chart:%s' got a %s but chart does not exist.",
                          rrdhost_hostname(host), chart, cmd);
        return NULL;
    }

    RRDSET *st = rrdset_acquired_to_rrdset(sta);

    if(unlikely(rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE))) {
        rrdset_acquired_release(parser->user.st_ref.lookup);
        parser->user.st_ref.lookup = sta;
    }
    else
        rrdset_acquired_release(sta);

    return st;
}

static ALWAYS_INLINE ssize_t pluginsd_parse_rrd_slot(char **words, size_t num_words, size_t max_slot) {
    // Contract: max_slot must fit in ssize_t so the (ssize_t) cast below stays
    // non-negative. All callers pass small compile-time caps (PLUGINSD_*_SLOT_MAX),
    // so for the inlined constant this check is folded away by the compiler.
    internal_fatal(max_slot > (size_t)SSIZE_MAX,
                   "PLUGINSD: max_slot %zu exceeds SSIZE_MAX", max_slot);

    ssize_t slot = -1;
    char *id = get_word(words, num_words, 1);
    // Words are NUL-terminated and && short-circuits left-to-right, so each id[k]
    // is read only after id[0..k-1] matched the non-NUL "SLOT" chars. A shorter word
    // (e.g. "X" or "SLOT") fails an earlier comparison or hits the terminator at id[4],
    // so these fixed-index reads never go past the token's NUL. No bounds check needed.
    if(id && id[0] == PLUGINSD_KEYWORD_SLOT[0] && id[1] == PLUGINSD_KEYWORD_SLOT[1] &&
       id[2] == PLUGINSD_KEYWORD_SLOT[2] && id[3] == PLUGINSD_KEYWORD_SLOT[3] && id[4] == ':') {
        unsigned long long parsed_slot = str2ull_encoded(&id[5]);
        if(unlikely(parsed_slot > max_slot)) {
            nd_log_limit_static_global_var(erl_slot, 1, 0);
            nd_log_limit(&erl_slot, NDLS_COLLECTORS, NDLP_WARNING,
                         "PLUGINSD: ignoring invalid SLOT value '%s' above the supported maximum %zu",
                         &id[5], max_slot);
            // slot 0 means: the SLOT word was present (so the caller still advances its
            // word index), but the value is unusable as a cache index. Each caller
            // handles slot < 1 per its own path -- chart lookups fall back to finding
            // the chart by id, and dimension caching switches to the non-slotted
            // (by-position) path (pluginsd_rrddim_put_to_slot sets dims_with_slots=false).
            slot = 0;
        }
        else
            slot = (ssize_t)parsed_slot;
    }

    return slot;
}

static inline void pluginsd_rrdset_cache_put_to_slot(PARSER *parser, RRDSET *st, ssize_t slot, bool obsolete) {
    // clean possible old cached data
    rrdset_pluginsd_receive_unslot(st);

    if(unlikely(slot < 1 || slot >= INT32_MAX))
        return;

    RRDHOST *host = st->rrdhost;

    if(unlikely((size_t)slot > host->stream.rcv.pluginsd_chart_slots.size)) {
        spinlock_lock(&host->stream.rcv.pluginsd_chart_slots.spinlock);
        size_t old_slots = host->stream.rcv.pluginsd_chart_slots.size;
        size_t new_slots = (old_slots < PLUGINSD_MIN_RRDSET_POINTERS_CACHE) ? PLUGINSD_MIN_RRDSET_POINTERS_CACHE : old_slots * 2;

        if(new_slots < (size_t)slot)
            new_slots = slot;

        host->stream.rcv.pluginsd_chart_slots.array =
                reallocz(host->stream.rcv.pluginsd_chart_slots.array, new_slots * sizeof(RRDSET *));

        for(size_t i = old_slots; i < new_slots ;i++)
            host->stream.rcv.pluginsd_chart_slots.array[i] = NULL;

        host->stream.rcv.pluginsd_chart_slots.size = new_slots;
        spinlock_unlock(&host->stream.rcv.pluginsd_chart_slots.spinlock);

        rrd_slot_memory_added((new_slots - old_slots) * sizeof(RRDSET *));
    }

    host->stream.rcv.pluginsd_chart_slots.array[slot - 1] = st;
    st->pluginsd.last_slot = (int32_t)slot - 1;
    parser->user.cleanup_slots = obsolete;
}

static ALWAYS_INLINE RRDSET *pluginsd_rrdset_cache_get_from_slot(PARSER *parser, RRDHOST *host, const char *id, ssize_t slot, const char *keyword) {
    if(unlikely(slot < 1 || (size_t)slot > host->stream.rcv.pluginsd_chart_slots.size))
        return pluginsd_find_chart(parser, host, id, keyword);

    RRDSET *st = host->stream.rcv.pluginsd_chart_slots.array[slot - 1];

    if(st) {
        internal_fatal(string_strcmp(st->id, id) != 0,
                       "PLUGINSD: wrong chart in slot %zd, expected '%s', found '%s'",
                       slot - 1, id, string2str(st->id));

        // Every unslot clears the chart's slot and lookups do not cache obsolete charts, so an obsolete chart is
        // cached only while it is the scope chart, whose scope holds a reference to it. Look up any other
        // obsolete chart, to hold one.
        if(unlikely(rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE) &&
                    !(st == parser->user.st && parser->user.st_ref.scope)))
            st = NULL;
    }

    if(!st) {
        st = pluginsd_find_chart(parser, host, id, keyword);

        // not an obsolete chart: the caller may fail to make it the scope chart, and then nothing would hold it
        if(st && !rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE))
            pluginsd_rrdset_cache_put_to_slot(parser, st, slot, false);
    }

    return st;
}

static inline SN_FLAGS pluginsd_parse_storage_number_flags(const char *flags_str) {
    SN_FLAGS flags = SN_FLAG_NONE;

    char c;
    while ((c = *flags_str++)) {
        switch (c) {
            case 'A':
                flags |= SN_FLAG_NOT_ANOMALOUS;
                break;

            case 'R':
                flags |= SN_FLAG_RESET;
                break;

            case 'E':
                flags = SN_EMPTY_SLOT;
                return flags;

            default:
                internal_error(true, "Unknown SN_FLAGS flag '%c'", c);
                break;
        }
    }

    return flags;
}

#endif //NETDATA_PLUGINSD_INTERNALS_H
