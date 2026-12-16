// SPDX-License-Identifier: GPL-3.0-or-later
#include "snapshot.h"

#include <pthread.h>
#include <stdlib.h>
#include <string.h>

typedef struct {
    JVM_ROW row;
    JVM_JOB job;
    JVM_SCOPE primary;
    char key[JVM_HASH_SIZE];
} SLOT;

struct jvm_cache {
    pthread_mutex_t lock;
    uint64_t lifetime_us, next_request, next_sequence;
    JVM_SCAN scan;
    uint64_t reader;
    JVM_READER_STATE reader_state;
    size_t capacity, count, capacity_loss, conflicts;
    SLOT slots[];
};

JVM_CACHE *jvm_cache_create(uint64_t producer, size_t capacity, uint64_t interval_us) {
    if (!producer || !capacity || capacity > JVM_CACHE_MAX || !interval_us || interval_us > UINT64_MAX / 2)
        return NULL;

    JVM_CACHE *c = calloc(1, sizeof(*c) + capacity * sizeof(SLOT));
    if (!c)
        return NULL;
    if (pthread_mutex_init(&c->lock, NULL)) {
        free(c);
        return NULL;
    }
    c->scan.producer = producer;
    c->capacity = capacity;
    c->lifetime_us = jvm_lifetime_us(interval_us);
    return c;
}

void jvm_cache_destroy(JVM_CACHE *c) {
    pthread_mutex_destroy(&c->lock);
    free(c);
}

static void end_attempt(JVM_ROW *row, JVM_ATTEMPT reason) {
    row->pending = false;
    row->attempt = reason;
    row->failure = JVM_PERFDATA_OK;
}

static void invalidate(SLOT *slot) {
    // Reconfirmation alone cannot revive a sample. Preserve the last status unless a read is pending.
    if (slot->row.sequence)
        slot->row.sample_invalidated = true;
    if (slot->row.pending)
        end_attempt(&slot->row, JVM_CANCELLED);
}

static void set_reader(JVM_CACHE *c, uint64_t generation, JVM_READER_STATE state) {
    c->reader = generation;
    c->reader_state = state;
    for (size_t i = 0; i < c->count; i++)
        invalidate(&c->slots[i]);
}

void jvm_cache_shutdown(JVM_CACHE *c) {
    pthread_mutex_lock(&c->lock);
    set_reader(c, c->reader, JVM_READER_STOPPED);
    pthread_mutex_unlock(&c->lock);
}

bool jvm_cache_reader(JVM_CACHE *c, uint64_t generation, JVM_READER_STATE state) {
    pthread_mutex_lock(&c->lock);
    bool ok = c->reader_state != JVM_READER_STOPPED &&
              ((state == JVM_READER_OFFLINE && !c->count && generation == c->reader) ||
               (state == JVM_READER_ONLINE && generation > c->reader) ||
               ((state == JVM_READER_LOST || state == JVM_READER_INCOMPATIBLE) &&
                ((generation == c->reader && c->reader_state == JVM_READER_ONLINE) ||
                 (generation > c->reader && c->reader_state != JVM_READER_ONLINE))));
    if (ok)
        set_reader(c, generation, state);
    pthread_mutex_unlock(&c->lock);
    return ok;
}

static SLOT *find_pid(JVM_CACHE *c, uint64_t pid) {
    for (size_t i = 0; i < c->count; i++)
        if (c->slots[i].row.owner.pid == pid)
            return &c->slots[i];
    return NULL;
}

static bool scan_valid(JVM_SCAN s, const JVM_OWNER *owners) {
    if (!s.boot_us || s.count > JVM_CACHE_MAX || (s.count && !owners) || s.omitted > SIZE_MAX - s.count ||
        (s.state != JVM_SCAN_COMPLETE && s.state != JVM_SCAN_PARTIAL && s.state != JVM_SCAN_FAILED) ||
        s.deferred > SIZE_MAX - s.count - s.omitted ||
        (s.state == JVM_SCAN_FAILED && (s.count || s.omitted || s.deferred)))
        return false;
    for (size_t i = 0; i < s.count; i++) {
        if (!jvm_owner_valid(owners[i]))
            return false;
        for (size_t j = 0; j < i; j++)
            if (owners[i].pid == owners[j].pid)
                return false;
    }
    return true;
}

// A slot may survive an incomplete scan or a delayed reply. Never reuse an
// observation or a pending ticket across a change of primary workload.
static void confirm_role(SLOT *slot, const JVM_ROLE *role) {
    JVM_SCOPE primary = role && role->primary ? role->scope : JVM_PROCESS;
    if (slot->primary != primary || (primary != JVM_PROCESS && strcmp(slot->key, role->key))) {
        invalidate(slot);
        slot->primary = primary;
        if (primary != JVM_PROCESS)
            memcpy(slot->key, role->key, sizeof(slot->key));
    }
    slot->row.confirmed = true;
}

bool jvm_cache_scan(JVM_CACHE *c, JVM_SCAN scan, const JVM_OWNER *owners, const JVM_ROLE *roles) {
    if (!scan_valid(scan, owners))
        return false;

    pthread_mutex_lock(&c->lock);
    if (c->reader_state == JVM_READER_STOPPED || scan.producer != c->scan.producer ||
        scan.revision <= c->scan.revision || scan.boot_us < c->scan.boot_us) {
        pthread_mutex_unlock(&c->lock);
        return false;
    }

    // Only the scanner can assert completeness. A clipped input never proves absence.
    if (scan.omitted)
        scan.state = JVM_SCAN_PARTIAL;
    c->scan = scan;
    c->capacity_loss = scan.deferred;
    c->conflicts = 0;

    // A complete pass supplies the broker's admission order. Rotation evicts a cache
    // entry, never proves a departure. On partial passes preserve every incumbent.
    size_t selected = scan.count;
    if (scan.state == JVM_SCAN_COMPLETE && selected > c->capacity) {
        c->capacity_loss += selected - c->capacity;
        selected = c->capacity;
    }
    for (size_t i = 0; i < c->count; i++)
        c->slots[i].row.confirmed = false;
    for (size_t i = 0; i < selected; i++) {
        SLOT *slot = find_pid(c, owners[i].pid);
        if (slot && jvm_same_owner(slot->row.owner, owners[i]))
            confirm_role(slot, roles ? &roles[i] : NULL);
    }

    // A partial sighting of another incarnation cannot take over a PID slot.
    for (size_t i = 0; i < c->count;) {
        SLOT *slot = &c->slots[i];
        if (!slot->row.confirmed) {
            if (scan.state == JVM_SCAN_COMPLETE) {
                *slot = c->slots[--c->count];
                continue;
            }
            invalidate(slot);
        }
        i++;
    }
    for (size_t i = 0; i < selected; i++) {
        SLOT *slot = find_pid(c, owners[i].pid);
        if (slot && slot->row.confirmed)
            continue;
        if (slot)
            c->conflicts++;
        else if (c->count == c->capacity)
            c->capacity_loss++;
        else {
            slot = &c->slots[c->count++];
            *slot = (SLOT){.row.owner = owners[i]};
            confirm_role(slot, roles ? &roles[i] : NULL);
        }
    }
    pthread_mutex_unlock(&c->lock);
    return true;
}

static bool fresh(const JVM_CACHE *c, uint64_t start, uint64_t now) {
    return start && now >= start && now - start <= c->lifetime_us;
}

bool jvm_cache_begin(JVM_CACHE *c, JVM_OWNER owner, JVM_TIME now, JVM_JOB *job) {
    pthread_mutex_lock(&c->lock);
    SLOT *s = find_pid(c, owner.pid);
    bool ok = c->reader_state == JVM_READER_ONLINE && s && s->row.confirmed &&
              jvm_same_owner(s->row.owner, owner) && c->next_request != UINT64_MAX && now.wall_us &&
              fresh(c, c->scan.boot_us, now.boot_us) && now.boot_us >= s->row.received.boot_us &&
              now.boot_us >= s->job.started.boot_us;
    if (ok && s->row.pending) {
        if (fresh(c, s->job.started.boot_us, now.boot_us))
            ok = false;
        else
            end_attempt(&s->row, JVM_EXPIRED);
    }
    if (ok) {
        s->job = (JVM_JOB){owner, c->scan.producer, c->reader, c->scan.revision, ++c->next_request, now};
        s->row.last_request = s->job.request;
        s->row.pending = true;
        *job = s->job;
    }
    pthread_mutex_unlock(&c->lock);
    return ok;
}

static SLOT *outstanding(JVM_CACHE *c, const JVM_JOB *job) {
    SLOT *s = find_pid(c, job->owner.pid);
    return s && s->row.pending && jvm_job_equal(&s->job, job) ? s : NULL;
}

bool jvm_cache_fail(JVM_CACHE *c, const JVM_JOB *job, JVM_ATTEMPT reason) {
    if (reason < JVM_EXPIRED || reason > JVM_BAD_RESULT)
        return false;

    pthread_mutex_lock(&c->lock);
    SLOT *s = outstanding(c, job);
    if (s)
        end_attempt(&s->row, reason);
    pthread_mutex_unlock(&c->lock);
    return s != NULL;
}

// Bound scheduling skew between the two clock calls. Discard readings spanning a clock step.
// Never adjust a wall timestamp or use it to extend the elapsed lifetime.
static bool ordered(JVM_TIME a, JVM_TIME b) {
    if (b.boot_us < a.boot_us || b.wall_us < a.wall_us)
        return false;
    uint64_t boot = b.boot_us - a.boot_us, wall = b.wall_us - a.wall_us;
    return (boot > wall ? boot - wall : wall - boot) <= 10000;
}

static JVM_PROGRESS progress(JVM_TIMER *timer, const JVM_REPLY *r, uint64_t lifetime_us) {
    JVM_SIGNAL ticks = r->data.ticks;
    if (ticks.state != JVM_SIGNAL_PRESENT)
        return JVM_PROGRESS_UNKNOWN;

    uint64_t read_us = r->observed.boot_us;
    if (!timer->since_us || ticks.value != timer->ticks)
        *timer = (JVM_TIMER){ticks.value, read_us, timer->since_us != 0};

    // The publisher can see the same observation on more than one wakeup.
    if (read_us == timer->since_us)
        return timer->advanced ? JVM_PROGRESS_ADVANCED : JVM_PROGRESS_UNKNOWN;
    return read_us - timer->since_us >= lifetime_us ? JVM_PROGRESS_STALLED : JVM_PROGRESS_REPEATED;
}

void jvm_row_restore_progress(JVM_ROW *row, JVM_TIMER *history, uint64_t lifetime_us) {
    // Keep the first observation of each new value, even if the publisher woke up late.
    if (!history->since_us)
        *history = row->timer;
    else if (row->timer.ticks > history->ticks)
        *history = (JVM_TIMER){row->timer.ticks, row->timer.since_us, true};

    if (!row->eligible || row->sample.data.ticks.state != JVM_SIGNAL_PRESENT)
        return;

    // A readmitted slot has less evidence than the retained history of this same owner.
    if (row->timer.ticks < history->ticks) {
        row->attempt = JVM_BAD_RESULT;
        row->progress = JVM_PROGRESS_UNKNOWN;
        row->eligible = false;
        return;
    }
    row->progress = progress(history, &row->sample, lifetime_us);
    row->eligible = row->progress != JVM_PROGRESS_STALLED;
}

static JVM_ATTEMPT check_result(const JVM_CACHE *c, const SLOT *s, const JVM_REPLY *r, JVM_TIME now) {
    if (!fresh(c, r->job.started.boot_us, now.boot_us) || !fresh(c, c->scan.boot_us, now.boot_us))
        return JVM_EXPIRED;

    if (!jvm_reply_valid(r) || !ordered(r->job.started, r->observed) || !ordered(r->observed, now) ||
        (s->row.sequence && (r->observed.boot_us <= s->row.sample.observed.boot_us ||
                             r->observed.wall_us <= s->row.sample.observed.wall_us)) ||
        (r->data.ticks.state == JVM_SIGNAL_PRESENT && r->data.ticks.value < s->row.timer.ticks))
        return JVM_BAD_RESULT;
    return r->status == JVM_PERFDATA_OK ? JVM_ACCEPTED : JVM_DECODE_FAILED;
}

bool jvm_cache_finish(JVM_CACHE *c, const JVM_REPLY *r, JVM_TIME now) {
    pthread_mutex_lock(&c->lock);
    SLOT *s = outstanding(c, &r->job);
    bool accepted = false;
    if (s) {
        JVM_ATTEMPT result = check_result(c, s, r, now);
        end_attempt(&s->row, result);
        if (result == JVM_DECODE_FAILED)
            s->row.failure = r->status;
        if (result == JVM_ACCEPTED) {
            s->row.sample_invalidated = false;
            s->row.sequence = ++c->next_sequence;
            s->row.progress = progress(&s->row.timer, r, c->lifetime_us);
            s->row.sample = *r;
            s->row.received = now;
            accepted = true;
        }
    }
    pthread_mutex_unlock(&c->lock);
    return accepted;
}

static bool eligible(const JVM_CACHE *c, const JVM_ROW *r, uint64_t now) {
    return c->reader_state == JVM_READER_ONLINE && r->confirmed && r->attempt == JVM_ACCEPTED &&
           !r->sample_invalidated && r->progress != JVM_PROGRESS_STALLED && fresh(c, c->scan.boot_us, now) &&
           now >= r->received.boot_us && fresh(c, r->sample.job.started.boot_us, now);
}

void jvm_cache_view(JVM_CACHE *c, uint64_t now, JVM_VIEW *v) {
    pthread_mutex_lock(&c->lock);
    v->scan = c->scan;
    v->lifetime_us = c->lifetime_us;
    v->scan_expired = !fresh(c, c->scan.boot_us, now);
    v->membership_complete = !v->scan_expired && c->scan.state == JVM_SCAN_COMPLETE && !c->capacity_loss;
    v->reader = c->reader;
    v->reader_state = c->reader_state;
    v->count = c->count;
    v->capacity_loss = c->capacity_loss;
    v->conflicts = c->conflicts;
    for (size_t i = 0; i < c->count; i++) {
        const SLOT *s = &c->slots[i];
        JVM_ROW *r = &v->rows[i];
        *r = s->row;
        if (r->sequence) {
            uint64_t start = r->sample.job.started.boot_us;
            r->age_us = now >= start ? now - start : UINT64_MAX;
            r->sample_expired = !fresh(c, start, now);
        }
        if (r->pending && now >= s->job.started.boot_us && !fresh(c, s->job.started.boot_us, now))
            end_attempt(r, JVM_EXPIRED);
        r->eligible = eligible(c, r, now);
    }
    pthread_mutex_unlock(&c->lock);
}

bool jvm_cache_current(JVM_CACHE *c, const JVM_REPLY *sample, uint64_t now) {
    pthread_mutex_lock(&c->lock);
    SLOT *s = find_pid(c, sample->job.owner.pid);
    bool ok = s && jvm_job_equal(&sample->job, &s->row.sample.job) && eligible(c, &s->row, now);
    pthread_mutex_unlock(&c->lock);
    return ok;
}
