// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include "inventory.h"

typedef struct jvm_cache JVM_CACHE;

typedef enum {
    JVM_READER_OFFLINE,
    JVM_READER_ONLINE,
    JVM_READER_LOST,
    JVM_READER_INCOMPATIBLE,
    JVM_READER_STOPPED,
} JVM_READER_STATE;

typedef enum {
    JVM_WAITING,
    JVM_ACCEPTED,
    JVM_DECODE_FAILED,
    JVM_EXPIRED,
    JVM_NO_FILE,
    JVM_DENIED,
    JVM_AMBIGUOUS,
    JVM_BUDGET,
    JVM_CANCELLED,
    JVM_WORKER_EXIT,
    JVM_CHANNEL_ERROR,
    JVM_BAD_RESULT,
} JVM_ATTEMPT;

typedef enum {
    JVM_PROGRESS_UNKNOWN,
    JVM_PROGRESS_ADVANCED,
    JVM_PROGRESS_REPEATED,
    JVM_PROGRESS_STALLED,
} JVM_PROGRESS;

typedef struct {
    uint64_t ticks, since_us;
    bool advanced; // the first observation of this value followed a lower one
} JVM_TIMER;

typedef struct {
    JVM_OWNER owner;
    bool confirmed; // explicitly seen in this scan
    bool pending;
    JVM_ATTEMPT attempt; // most recent finished attempt, independent of any pending one
    JVM_PERFDATA_STATUS failure; // only for JVM_DECODE_FAILED
    uint64_t last_request;
    uint64_t sequence; // nonzero if there is a last successful read
    JVM_REPLY sample;
    JVM_TIME received;
    JVM_PROGRESS progress;
    JVM_TIMER timer; // last observed timer value and when it first appeared
    uint64_t age_us;
    bool sample_expired;
    bool sample_invalidated; // owner, primary role or reader continuity lost since the read
    bool eligible; // still check the sequence and individual signal states before emission
} JVM_ROW;

// A failed retry leaves the old sample in the slot. Keep the newer attempt's reason.
static inline void jvm_row_reject_observation(JVM_ROW *row) {
    if (row->eligible)
        row->attempt = JVM_BAD_RESULT;
    row->progress = JVM_PROGRESS_UNKNOWN;
    row->eligible = false;
}

// Reconcile a copied row with the retained timer of the same process incarnation.
void jvm_row_restore_progress(JVM_ROW *row, JVM_TIMER *history, uint64_t lifetime_us);

typedef struct {
    JVM_SCAN scan;
    uint64_t lifetime_us;
    uint64_t reader;
    JVM_READER_STATE reader_state;
    bool scan_expired;
    bool membership_complete; // only this makes absence from rows authoritative
    size_t count, capacity_loss, conflicts; // same-PID conflicts require a complete scan
    JVM_ROW rows[JVM_CACHE_MAX];
} JVM_VIEW;

// One cache per producer incarnation. Use a new nonzero epoch for each new producer.
// Join users after shutdown and before destroy. No borrowed pointers survive a call.
JVM_CACHE *jvm_cache_create(uint64_t producer, size_t capacity, uint64_t interval_us);
void jvm_cache_shutdown(JVM_CACHE *cache);
void jvm_cache_destroy(JVM_CACHE *cache);

bool jvm_cache_reader(JVM_CACHE *cache, uint64_t generation, JVM_READER_STATE state);
bool jvm_cache_scan(JVM_CACHE *cache, JVM_SCAN scan, const JVM_OWNER *owners, const JVM_ROLE *roles);

// Reserve before lookup. Fail the exact reservation if dispatch, decoding transport or
// the broker's post-read identity check fails. No work under the PID or output lock.
bool jvm_cache_begin(JVM_CACHE *cache, JVM_OWNER owner, JVM_TIME now, JVM_JOB *job);
bool jvm_cache_fail(JVM_CACHE *cache, const JVM_JOB *job, JVM_ATTEMPT reason);
bool jvm_cache_finish(JVM_CACHE *cache, const JVM_REPLY *reply, JVM_TIME now);

// Readers own their buffers. Recheck a copied row immediately before delayed output.
void jvm_cache_view(JVM_CACHE *cache, uint64_t boot_us, JVM_VIEW *view);
bool jvm_cache_current(JVM_CACHE *cache, const JVM_REPLY *sample, uint64_t boot_us);
