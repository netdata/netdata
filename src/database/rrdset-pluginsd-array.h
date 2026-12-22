// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_RRDSET_PLUGINSD_ARRAY_H
#define NETDATA_RRDSET_PLUGINSD_ARRAY_H

// This header must be included AFTER rrddim.h to get the full struct pluginsd_rrddim definition

#include "rrddim.h"

// --------------------------------------------------------------------------------------------------------------------
// Reference-counted array for pluginsd dimension caching
//
// Each chart caches its slot -> RRDDIM_ACQUIRED lookups in a PRD_ARRAY. A reference keeps the array memory
// alive; it does not protect the entries. Moving entries to a new array and detaching the array from the chart
// happen under st->pluginsd.spinlock; RRDDIM_ACQUIRED references are released after unlocking.
//
// - Lifecycle, not locking, keeps the collector and cleanup apart: cleanup MUST run only after the chart's
//   collector has stopped. A collector registers by storing collector_tid without the spinlock, so the
//   collector_tid checks below are a safety net, not a guarantee. Host teardown does not enforce the rule:
//   stream_receiver_signal_to_stop_and_wait() gives up after about 2 seconds, and
//   rrdhost_pluginsd_receive_chart_slots_free() then clears collector_tid and cleans up regardless.
// - The active collector (st->pluginsd.collector_tid == its tid) reads the array and writes its entries
//   without the spinlock or a reference. Unslot and cleanup called from other threads check collector_tid
//   under the spinlock and skip while a different thread is registered as the collector.
// - Growth is not lock-free. The collector allocates the larger array outside the spinlock, re-checks the size
//   under it, then copies the entries, clears them in the old array, swaps the pointer and releases the old
//   array.
// - Unslot skips detaching if a different thread is the collector (it still clears the host's slot mapping).
//   The collector itself borrows the array; any other caller takes a reference and detaches only if the
//   refcount is exactly 2 (the chart's and its own). Entries are detached under the spinlock and their
//   RRDDIM_ACQUIRED references released after unlocking.
// - Cleanup also skips if a different thread is the collector. A call from the collector itself is a lifecycle
//   violation: fatal with NETDATA_INTERNAL_CHECKS, otherwise it clears collector_tid and continues. It swaps the
//   array pointer to NULL under the spinlock and, after unlocking, releases the entries and the array only if
//   it holds the only reference. With any other refcount it drops its own reference and returns, leaving the
//   entries in the array (fatal with NETDATA_INTERNAL_CHECKS).
// --------------------------------------------------------------------------------------------------------------------

typedef struct pluginsd_rrddim_array {
    int32_t refcount;                    // Reference count (atomic)
    size_t size;                         // Number of entries in the array
    struct pluginsd_rrddim entries[];    // Flexible array member
} PRD_ARRAY;

// --------------------------------------------------------------------------------------------------------------------
// API Functions
// --------------------------------------------------------------------------------------------------------------------

// Create a new array with the specified size and refcount=1
// size is expected to be bounded by the caller: pluginsd slot input is capped at
// the parser (PLUGINSD_DIMENSION_SLOT_MAX) and the no-slots path uses the dimension
// count, so the size multiplication below cannot overflow. The check documents and
// guards that invariant against any future unbounded caller (debug builds only).
static inline PRD_ARRAY *prd_array_create(size_t size) {
    internal_fatal(size > (SIZE_MAX - sizeof(PRD_ARRAY)) / sizeof(struct pluginsd_rrddim),
                   "PRD_ARRAY: requested size %zu would overflow the allocation", size);
    PRD_ARRAY *arr = callocz(1, sizeof(PRD_ARRAY) + size * sizeof(struct pluginsd_rrddim));
    arr->refcount = 1;
    arr->size = size;
    rrd_slot_memory_added(sizeof(PRD_ARRAY) + size * sizeof(struct pluginsd_rrddim));
    return arr;
}

// Acquire a reference to the array when spinlock is ALREADY HELD
// Returns NULL if no array exists
// The caller MUST call prd_array_release() when done
// Use this when you need to do additional checks (e.g., collector_tid) under the same spinlock
static inline PRD_ARRAY *prd_array_acquire_locked(PRD_ARRAY **array_ptr) {
    PRD_ARRAY *arr = *array_ptr;
    if (arr) {
        __atomic_fetch_add(&arr->refcount, 1, __ATOMIC_ACQ_REL);
    }
    return arr;
}

// Acquire a reference to the array stored in the atomic pointer location
// Returns NULL if no array exists
// The caller MUST call prd_array_release() when done
//
// Takes the spinlock only for the load and the increment, for paths that do not already hold it.
// Only valid while no collector is active (collector_tid == 0). Currently unused: unslot holds the spinlock
// and calls prd_array_acquire_locked(), and the active collector borrows the array with prd_array_get_unsafe().
static inline PRD_ARRAY *prd_array_acquire(PRD_ARRAY **array_ptr, SPINLOCK *spinlock) {
    spinlock_lock(spinlock);
    PRD_ARRAY *arr = prd_array_acquire_locked(array_ptr);
    spinlock_unlock(spinlock);
    return arr;
}

// Release a reference to the array
// If this was the last reference (refcount becomes 0), the array is freed
// Safe to call with NULL
static inline void prd_array_release(PRD_ARRAY *arr) {
    if (!arr)
        return;

    int32_t old_refcount = __atomic_load_n(&arr->refcount, __ATOMIC_ACQUIRE);
    while(true) {
        if(unlikely(old_refcount <= 0)) {
            // Keep the object stable and avoid driving refcount further negative on
            // repeated misuse. Log in all builds; internal_fatal adds extra checks.
            nd_log_limit_static_global_var(erl_prd_refcount_underflow, 1, 0);
            nd_log_limit(&erl_prd_refcount_underflow, NDLS_DAEMON, NDLP_WARNING,
                         "PRD_ARRAY: refcount underflow (was %d) - double release detected",
                         old_refcount);
            internal_fatal(true,
                           "PRD_ARRAY: refcount underflow (was %d) - double release detected", old_refcount);
            return;
        }

        if(__atomic_compare_exchange_n(&arr->refcount, &old_refcount, old_refcount - 1,
                                       false, __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE))
            break;
    }

    if(old_refcount == 1) {
        // We were the last reference - free the array
        // Note: The caller is responsible for releasing any RRDDIM_ACQUIRED references
        // in the entries before the final release
        rrd_slot_memory_removed(sizeof(PRD_ARRAY) + arr->size * sizeof(struct pluginsd_rrddim));
        freez(arr);
    }
}

// Atomically swap the array pointer; new_arr may be NULL to clear it. Returns the old array, whose reference
// the caller now owns and must release (or NULL). The exchange moves no entries: growth copies them into the
// new array under st->pluginsd.spinlock before swapping; cleanup swaps to NULL under the spinlock and, after
// unlocking, releases the entries only if it holds the only reference.
static inline PRD_ARRAY *prd_array_replace(PRD_ARRAY **array_ptr, PRD_ARRAY *new_arr) {
    return __atomic_exchange_n(array_ptr, new_arr, __ATOMIC_ACQ_REL);
}

// Get the current array without acquiring a reference (for quick NULL checks or
// when external synchronization guarantees the array won't be freed)
// WARNING: The returned pointer may become invalid at any time unless:
// - The caller holds the spinlock, OR
// - The caller is the active collector (collector_tid is its tid): unslot and cleanup from other threads skip
//   the array while it is registered
static inline PRD_ARRAY *prd_array_get_unsafe(PRD_ARRAY **array_ptr) {
    return __atomic_load_n(array_ptr, __ATOMIC_ACQUIRE);
}

#endif // NETDATA_RRDSET_PLUGINSD_ARRAY_H
