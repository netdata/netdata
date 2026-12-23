// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "publisher.h"
#include "identity.h"

#include <limits.h>
#include <poll.h>
#include <pthread.h>
#include <sys/eventfd.h>
#include <sys/stat.h>

#define JVM_NEW_PER_HOUR 128U
#define HOUR_US (3600ULL * USEC_PER_SEC)

typedef struct {
    char key[JVM_HISTORY_KEY_SIZE];
    JVM_OWNER owner;
    JVM_ROLE labels;
    JVM_TIMER timer;
    uint64_t sequence, last_wall_us;
    unsigned defined, emitted_rates;
    bool baseline, dropped;
} HISTORY;

typedef struct {
    JVM_SUPERVISOR *supervisor;
    JVM_REPORT report;
    HISTORY histories[JVM_CACHE_MAX];
    struct {
        char key[JVM_HISTORY_KEY_SIZE];
        uint64_t last_admitted;
    } starts[JVM_NEW_PER_HOUR];
    char boot[33];
    uint64_t summary_revision, checked_clipped_revision;
    bool summary_defined, coverage_defined, pipe, retried;
    int stop;
    pthread_t thread;
} PUBLISHER;

// Only the publisher touches histories. A Function copies the latest report before doing any formatting.
static PUBLISHER *publisher;
static pthread_mutex_t report_lock = PTHREAD_MUTEX_INITIALIZER;
static JVM_REPORT latest;
static uint64_t scanning;

void jvm_publisher_scanning(uint64_t revision) {
    __atomic_store_n(&scanning, revision, __ATOMIC_RELEASE);
}

void jvm_report_copy(JVM_REPORT *report) {
    pthread_mutex_lock(&report_lock);
    *report = latest;
    pthread_mutex_unlock(&report_lock);
}

typedef struct {
    char text[PIPE_BUF];
    size_t len;
} BLOCK;

static void append(BLOCK *block, const char *format, ...) __attribute__((format(printf, 2, 3)));
static void append(BLOCK *block, const char *format, ...) {
    if (block->len >= sizeof(block->text))
        return;
    size_t left = sizeof(block->text) - block->len;
    va_list args;
    va_start(args, format);
    int n = vsnprintf(block->text + block->len, left, format, args);
    va_end(args);
    block->len += n < 0 || (size_t)n >= left ? left : (size_t)n;
}

// The existing writer flushes before unlocking. A writable Linux pipe has room for an atomic
// PIPE_BUF write. Grant the entire turn one short retry for transient mutex contention.
// Resolve a dropped sample before replacing this view, even when the pipe itself has room.
static bool send_block(PUBLISHER *p, const BLOCK *block, const JVM_REPLY *sample) {
    if (!p->pipe || !block->len || block->len >= sizeof(block->text))
        return false;
    if (netdata_mutex_trylock(&apps_and_stdout_mutex)) {
        if (p->retried)
            return false;
        p->retried = true;
        poll(NULL, 0, 10);
        if (netdata_mutex_trylock(&apps_and_stdout_mutex))
            return false;
    }

    bool sent = false;
    struct pollfd fd = {.fd = STDOUT_FILENO, .events = POLLOUT};
    if (p->report.discovery.view.scan.revision == __atomic_load_n(&scanning, __ATOMIC_ACQUIRE) &&
        (!sample || jvm_supervisor_current(p->supervisor, sample)) &&
        poll(&fd, 1, 0) == 1 && fd.revents == POLLOUT) {
        ssize_t n = write(fd.fd, block->text, block->len);
        if (n >= 0 && (size_t)n != block->len)
            _exit(1); // a partial protocol unit cannot be continued safely
        sent = n > 0;
    }
    netdata_mutex_unlock(&apps_and_stdout_mutex);
    return sent;
}

typedef struct {
    char name[32];
    const char *title, *units, *dimension;
    bool incremental;
} CHART;

enum { HEAP, GC, PHASES, THREADS, CLASSES, START, CHARTS };
static const CHART charts[CHARTS] = {
    [HEAP]    = {"heap_used", "Estimated JVM heap used", "bytes", "estimated", false},
    [GC]      = {"collections", "JVM garbage collections", "collections/s", "young", true},
    [PHASES]  = {"g1_concurrent_phases", "G1 concurrent phases", "phases/s", "phases", true},
    [THREADS] = {"platform_threads", "Live JVM platform threads", "threads", "live", false},
    [CLASSES] = {"classes_loaded", "Total JVM classes loaded", "classes", "loaded", false},
    [START]   = {"process_start_time", "JVM process start time since host boot", "seconds", "started", false},
};

void jvm_chart_contexts_json(BUFFER *wb, unsigned defined) {
    if (!defined) {
        buffer_json_add_array_item_string(wb, NULL);
        return;
    }

    buffer_json_add_array_item_array(wb);
    for (unsigned i = 0; i < CHARTS; i++) {
        if (defined & (1U << i)) {
            char context[sizeof("jvm.") - 1 + sizeof(charts[i].name)];
            snprintfz(context, sizeof(context) - 1, "jvm.%s", charts[i].name);
            buffer_json_add_array_item_string(wb, context);
        }
    }
    buffer_json_array_close(wb);
}

static bool labels_changed(const JVM_ROLE *a, const JVM_ROLE *b) {
    return strcmp(a->service, b->service) || strcmp(a->container, b->container) ||
           strcmp(a->image, b->image) || strcmp(a->name, b->name);
}

static void define_chart(BLOCK *b, unsigned i, const char *key, const JVM_ROLE *role) {
    const CHART *c = &charts[i];
    append(b, "CHART jvm.%s_%s '' '%s' '%s' runtime jvm.%s line %u %d '%s' 'apps.plugin' 'jvm'\n",
           key, c->name, c->title, c->units, c->name, 91000 + i, update_every, role ? "" : "obsolete");
    if (!role)
        return;

    append(b, "CLABEL jvm_id '%s' 1\n", key);
    if (*role->name)
        append(b, "CLABEL jvm_name '%s' 1\n", role->name);
    if (*role->service)
        append(b, "CLABEL service_name '%s' 1\n", role->service);
    if (*role->container)
        append(b, "CLABEL container_name '%s' 1\n", role->container);
    if (*role->image)
        append(b, "CLABEL image '%s' 1\n", role->image);
    append(b, "CLABEL_COMMIT\nDIMENSION %s '' %s 1 %d\n", c->dimension,
           c->incremental ? "incremental" : "absolute", i == START ? 1000 : 1);
    if (i == GC)
        append(b, "DIMENSION full '' incremental 1 1\n");
}

static unsigned render(BLOCK *b, const HISTORY *h, const JVM_ROLE *role, const JVM_REPLY *sample) {
    const JVM_PERFDATA *d = &sample->data;
    JVM_SIGNAL values[CHARTS] = {d->heap_used_bytes, d->young_collections, d->g1_concurrent_phases,
                                 d->live_threads, d->loaded_classes, {0}};
    // Packing a Unix epoch in a storage number loses short restart boundaries.
    if (system_hz)
        values[START] = (JVM_SIGNAL){JVM_SIGNAL_PRESENT, sample->job.owner.start_ticks * 1000 / system_hz};
    bool changed = labels_changed(&h->labels, role);
    unsigned defined = h->defined;
    for (unsigned i = 0; i < CHARTS; i++) {
        bool full = i == GC && d->full_collections.state == JVM_SIGNAL_PRESENT;
        bool present = values[i].state == JVM_SIGNAL_PRESENT;
        if (present || full) {
            if (changed || !(defined & (1U << i)))
                define_chart(b, i, h->key, role);
            defined |= 1U << i;
            append(b, "BEGIN jvm.%s_%s\n", h->key, charts[i].name);
            if (present)
                append(b, "SET %s = %"PRIu64"\n", charts[i].dimension, values[i].value);
            if (full)
                append(b, "SET full = %"PRIu64"\n", d->full_collections.value);
            uint64_t wall = sample->observed.wall_us;
            append(b, "END %"PRIu64" %"PRIu64" 1\n", wall / 1000000, wall % 1000000);
        }
        else if (changed && (defined & (1U << i)))
            define_chart(b, i, h->key, role);
    }
    return defined;
}

static bool claim(const JVM_ROLE *role, const char *key) {
    return role->primary && key[0] == (role->scope == JVM_SERVICE ? 's' : 'd') && !strcmp(role->key, key + 1);
}

static HISTORY *owner_history(PUBLISHER *p, JVM_OWNER owner) {
    for (size_t i = 0; i < JVM_CACHE_MAX; i++) {
        HISTORY *h = &p->histories[i];
        if (*h->key && jvm_same_owner(owner, h->owner))
            return h;
    }
    return NULL;
}

static bool retained(PUBLISHER *p, const HISTORY *h) {
    const JVM_DISCOVERY *d = &p->report.discovery;
    for (size_t i = 0; i < d->view.count; i++) {
        JVM_OWNER owner = d->view.rows[i].owner;
        if (jvm_same_owner(owner, h->owner))
            return true;
        // A claimant already charted under a different key cannot inherit this history.
        if (claim(&d->roles[i], h->key) && !owner_history(p, owner))
            return true;
    }
    return false;
}

static void retire_history(PUBLISHER *p, HISTORY *h) {
    BLOCK b = {0};
    for (unsigned j = 0; j < CHARTS; j++)
        if (h->defined & (1U << j))
            define_chart(&b, j, h->key, NULL);
    if (!h->defined || send_block(p, &b, NULL))
        *h = (HISTORY){0};
}

static void retire_clipped(PUBLISHER *p, const JVM_VIEW *v) {
    if (v->scan.state != JVM_SCAN_COMPLETE || v->scan_expired || !v->scan.deferred ||
        p->checked_clipped_revision == v->scan.revision || netdata_mutex_trylock(&apps_pids_mutex))
        return;

    // Discovery marks every candidate before selecting the rotating read window.
    // Check at most one PID per history once per scan. Release the PID lock before output.
    bool departed[JVM_CACHE_MAX] = {0};
    if (v->scan.revision == __atomic_load_n(&scanning, __ATOMIC_ACQUIRE)) {
        p->checked_clipped_revision = v->scan.revision;
        for (size_t i = 0; i < JVM_CACHE_MAX; i++) {
            const HISTORY *h = &p->histories[i];
            if (!*h->key)
                continue;
            const struct pid_stat *pid = find_pid_entry((pid_t)h->owner.pid);
            departed[i] = !pid || pid->jvm_last_scan != v->scan.revision ||
                          pid->jvm_last_birth != h->owner.start_ticks || pid->jvm_last_uid != h->owner.uid;
        }
    }
    netdata_mutex_unlock(&apps_pids_mutex);
    for (size_t i = 0; i < JVM_CACHE_MAX; i++)
        if (departed[i])
            retire_history(p, &p->histories[i]);
}

static void retire_absent(PUBLISHER *p) {
    const JVM_DISCOVERY *d = &p->report.discovery;
    if (!d->view.membership_complete) {
        retire_clipped(p, &d->view);
        return;
    }

    // Release a verified role change before matching successors, regardless of row order.
    // Missing parent evidence cannot revoke ownership. Process keys stay with the process.
    for (size_t i = 0; i < d->view.count; i++) {
        const JVM_ROW *row = &d->view.rows[i];
        if (!row->confirmed || !d->roles[i].primary)
            continue;
        HISTORY *h = owner_history(p, row->owner);
        if (h && h->key[0] != 'p' && !claim(&d->roles[i], h->key))
            h->owner = (JVM_OWNER){0};
    }
    for (size_t i = 0; i < JVM_CACHE_MAX; i++) {
        HISTORY *h = &p->histories[i];
        if (!*h->key || retained(p, h))
            continue;
        retire_history(p, h);
    }
}

static bool admit(PUBLISHER *p, const char *key, uint64_t now) {
    size_t next = JVM_NEW_PER_HOUR;
    for (size_t i = 0; i < JVM_NEW_PER_HOUR; i++) {
        if (!p->starts[i].last_admitted || now - p->starts[i].last_admitted >= HOUR_US)
            next = i;
        else if (!strcmp(p->starts[i].key, key)) {
            // A retired history is being admitted again. Keep one slot until this admission expires.
            p->starts[i].last_admitted = now;
            return true;
        }
    }
    if (next == JVM_NEW_PER_HOUR)
        return false;
    strncpyz(p->starts[next].key, key, sizeof(p->starts[next].key) - 1);
    p->starts[next].last_admitted = now;
    return true;
}

static HISTORY *new_history(PUBLISHER *p, const char *key, uint64_t now) {
    for (size_t i = 0; i < JVM_CACHE_MAX; i++) {
        HISTORY *h = &p->histories[i];
        if (*h->key)
            continue;
        if (!admit(p, key, now))
            return NULL;
        strncpyz(h->key, key, sizeof(h->key) - 1);
        return h;
    }
    return NULL;
}

// Even a claimant with no readable sample blocks transfer of a stable key.
static bool sole_claimant(const JVM_DISCOVERY *d, size_t index, const char *key, const HISTORY *previous) {
    for (size_t i = 0; i < d->view.count; i++) {
        if (i == index)
            continue;
        if (claim(&d->roles[i], key) || (previous && jvm_same_owner(d->view.rows[i].owner, previous->owner)))
            return false;
    }
    return true;
}

static HISTORY *admit_owner(PUBLISHER *p, size_t i) {
    const JVM_DISCOVERY *d = &p->report.discovery;
    const JVM_ROLE *role = &d->roles[i];
    const JVM_ROW *row = &d->view.rows[i];
    JVM_PUBLICATION *out = &p->report.owners[i];
    HISTORY *h = NULL;
    if (role->primary && d->view.membership_complete) {
        out->key[0] = role->scope == JVM_SERVICE ? 's' : 'd';
        strncpyz(out->key + 1, role->key, sizeof(out->key) - 2);
        for (size_t j = 0; j < JVM_CACHE_MAX; j++) {
            if (!strcmp(out->key, p->histories[j].key)) {
                h = &p->histories[j];
                break;
            }
        }
        if (!sole_claimant(d, i, out->key, h)) {
            h = NULL;
            out->key[0] = '\0';
        }
    }

    if (!*out->key) {
        if (role->sightings < JVM_PROCESS_SIGHTINGS) {
            if (!role->primary)
                out->state = JVM_OBSERVING;
            return NULL;
        }
        if (!*p->boot)
            return NULL;
        out->key[0] = 'p';
        jvm_process_key(row->owner, p->boot, out->key + 1);
    }

    out->state = JVM_AWAITING_READ;
    if (!row->eligible || row->sample.job.scan != d->view.scan.revision)
        return NULL;
    if (!h)
        h = new_history(p, out->key, d->view.scan.boot_us);
    if (!h) {
        out->state = JVM_LIMITED;
        return NULL;
    }

    // A successor inherits the published charts even if its first write fails.
    out->defined = h->defined;
    h->owner = row->owner;
    h->timer = row->timer;
    h->sequence = 0;
    h->emitted_rates = 0;
    h->baseline = false;
    h->dropped = false;
    return h;
}

static HISTORY *select_history(PUBLISHER *p, size_t i) {
    JVM_DISCOVERY *d = &p->report.discovery;
    JVM_ROW *row = &d->view.rows[i];
    JVM_PUBLICATION *out = &p->report.owners[i];
    out->state = JVM_UNCONFIRMED;
    if (!row->confirmed)
        return NULL;

    out->key[0] = '\0';
    out->state = JVM_UNCERTAIN;
    HISTORY *h = owner_history(p, row->owner);
    if (h) {
        // Process histories stay with the owner even when a stable role appears later.
        jvm_row_restore_progress(row, &h->timer, d->view.lifetime_us);
        if (h->key[0] != 'p' && !claim(&d->roles[i], h->key))
            return NULL;
        strncpyz(out->key, h->key, sizeof(out->key) - 1);
        out->defined = h->defined;
    }
    else {
        h = admit_owner(p, i);
        if (!h)
            return NULL;
    }

    // A rotated slot can forget the timestamp of charts still owned by this history.
    if (row->sequence > h->sequence && row->sample.observed.wall_us <= h->last_wall_us)
        jvm_row_reject_observation(row);
    if (!row->eligible) {
        out->state = JVM_AWAITING_READ;
        return NULL;
    }

    out->state = h->dropped ? JVM_OUTPUT_LOST : JVM_ADMITTED;
    out->baseline = h->baseline;
    return h;
}

static void publish_row(PUBLISHER *p, size_t i) {
    JVM_REPORT *r = &p->report;
    JVM_ROW *row = &r->discovery.view.rows[i];
    // Even an unadmitted candidate can appear in the Live table.
    JVM_ROLE *role = &r->discovery.roles[i];
    if (role->name_min_java > row->sample.data.java_major)
        role->name[0] = '\0';

    HISTORY *h = select_history(p, i);
    if (!h || h->sequence >= row->sequence)
        return;

    BLOCK b = {0};
    unsigned defined = render(&b, h, role, &row->sample);
    if (send_block(p, &b, &row->sample)) {
        unsigned rates = jvm_rate_mask(&row->sample.data);
        h->baseline = (rates & ~h->emitted_rates) != 0;
        h->emitted_rates |= rates;
        h->defined = defined;
        r->owners[i].defined = defined;
        h->labels = *role;
        h->last_wall_us = row->sample.observed.wall_us;
        h->dropped = false;
        r->owners[i].state = JVM_ADMITTED;
    }
    else {
        r->dropped++;
        h->dropped = true;
        r->owners[i].state = JVM_OUTPUT_LOST;
    }
    h->sequence = row->sequence;
    r->owners[i].baseline = h->baseline;
}

// Report one summary per scan after the normal completion window. Diagnostic loss is
// cumulative so the next successful update also accounts for a lost summary.
enum { COMPLETE, PARTIAL, UNAVAILABLE, WAITING, EXCLUDED, EXPIRED };
static unsigned coverage(const JVM_REPORT *r, size_t i) {
    const JVM_ROW *row = &r->discovery.view.rows[i];
    if (row->attempt == JVM_EXPIRED || row->sample_expired || row->progress == JVM_PROGRESS_STALLED)
        return EXPIRED;
    if (row->attempt == JVM_WAITING || r->owners[i].state == JVM_OBSERVING)
        return WAITING;
    if (!row->eligible || r->owners[i].state != JVM_ADMITTED)
        return UNAVAILABLE;
    return jvm_signals_complete(&row->sample.data) ? COMPLETE : PARTIAL;
}

typedef enum { SUMMARY_DEFINE, SUMMARY_UPDATE, SUMMARY_OBSOLETE } SUMMARY_ACTION;

static void summary_chart(BLOCK *b, SUMMARY_ACTION action, unsigned order, const char *name, const char *title,
                          const char *units, const char *const *dims, const uint64_t *values) {
    if (action != SUMMARY_UPDATE) {
        append(b, "CHART jvm.%s '' '%s' '%s' coverage jvm.%s line %u %d '%s' 'apps.plugin' 'jvm'\n",
               name, title, units, name, 91100 + order, update_every, action == SUMMARY_OBSOLETE ? "obsolete" : "");
        if (action == SUMMARY_OBSOLETE)
            return;
        for (size_t i = 0; dims[i]; i++)
            append(b, "DIMENSION %s '' absolute 1 1\n", dims[i]);
    }
    append(b, "BEGIN jvm.%s\n", name);
    for (size_t i = 0; dims[i]; i++)
        append(b, "SET %s = %"PRIu64"\n", dims[i], values[i]);
    append(b, "END\n");
}

static void summary(PUBLISHER *p) {
    JVM_REPORT *r = &p->report;
    JVM_VIEW *v = &r->discovery.view;
    bool idle = r->discovery.idle;
    p->summary_revision = v->scan.revision;
    if (idle && !p->summary_defined)
        return;

    // Advertise or withdraw the Function and its host charts in a single guarded write.
    BLOCK b = {0};
    if (idle)
        append(&b, PLUGINSD_KEYWORD_FUNCTION_DEL " GLOBAL \"jvm\"\n");
    else if (!p->summary_defined)
        append(&b, PLUGINSD_KEYWORD_FUNCTION " GLOBAL \"jvm\" %d \"%s\" \"top\" "HTTP_ACCESS_FORMAT" %d\n",
               PLUGINS_FUNCTIONS_TIMEOUT_DEFAULT, JVM_DESCRIPTION, (HTTP_ACCESS_FORMAT_CAST)JVM_ACCESS,
               NRPC_PRIORITY_DEFAULT / 10);

    uint64_t counts[6] = {[EXCLUDED] = r->discovery.excluded};
    uint64_t limited = 0;
    for (size_t i = 0; i < v->count; i++) {
        if (v->rows[i].confirmed)
            counts[coverage(r, i)]++;
        limited += r->owners[i].state == JVM_LIMITED;
    }
    SUMMARY_ACTION action = p->summary_defined ? SUMMARY_UPDATE : SUMMARY_DEFINE;
    if (idle)
        action = SUMMARY_OBSOLETE;
    bool failed = v->scan_expired || v->scan.state == JVM_SCAN_FAILED || v->scan.state == JVM_SCAN_NONE;
    summary_chart(&b, action, 0, "discovery", "JVM discovery", "state",
                  (const char *[]){"complete","partial","failed","clipped",NULL},
                  (uint64_t[]){v->membership_complete, !failed && v->scan.state == JVM_SCAN_PARTIAL,
                               failed, !!v->capacity_loss});
    uint64_t reader[5] = {0};
    reader[v->reader_state] = 1;
    summary_chart(&b, action, 1, "reader", "JVM reader", "state",
                  (const char *[]){"offline","online","lost","incompatible","stopped",NULL}, reader);
    summary_chart(&b, action, 2, "omissions", "JVM monitoring omissions", "omissions",
                  (const char *[]){"capacity","admission","output",NULL},
                  (uint64_t[]){v->capacity_loss, limited, r->dropped});
    if (idle ? p->coverage_defined : !failed)
        summary_chart(&b, p->coverage_defined ? action : SUMMARY_DEFINE, 3, "coverage", "Detected JVMs", "JVMs",
                      (const char *[]){"complete","partial","unavailable","waiting","excluded","expired",NULL}, counts);
    const JVM_READER_FAILURES *f = &r->discovery.failures;
    summary_chart(&b, action, 4, "reader_failures", "JVM reader failures since plugin start", "failures",
                  (const char *[]){"timeouts","exits","invalid_replies","startup","transport",NULL},
                  (uint64_t[]){f->timeouts, f->exits, f->invalid_replies, f->startup, f->transport});
    if (send_block(p, &b, NULL)) {
        p->summary_defined = !idle;
        p->coverage_defined = !idle && (p->coverage_defined || !failed);
    }
    else
        r->dropped++;
}

static void *publish(void *arg) {
    PUBLISHER *p = arg;
    struct pollfd fds[] = {{.fd = p->stop, .events = POLLIN},
                           {.fd = jvm_supervisor_events(p->supervisor), .events = POLLIN}};
    JVM_REPORT *r = &p->report;
    JVM_VIEW *v = &r->discovery.view;
    int wait = -1;
    for (;;) {
        int n = poll(fds, 2, wait);
        if (n < 0 && errno == EINTR)
            continue;
        if (n < 0 || fds[0].revents)
            break;
        if (fds[1].revents) {
            uint64_t value;
            if (read(fds[1].fd, &value, sizeof(value)) < 0 && errno != EINTR && errno != EAGAIN)
                break;
        }

        JVM_TIME now;
        if (!jvm_time_now(&now))
            break;
        if (!jvm_supervisor_view(p->supervisor, &r->discovery)) {
            v->scan.state = JVM_SCAN_FAILED;
            v->reader_state = JVM_READER_STOPPED;
        }
        p->retried = false;
        retire_absent(p);
        memset(r->owners, 0, sizeof(r->owners));
        for (size_t i = 0; i < v->count; i++)
            publish_row(p, i);

        uint64_t due = v->scan.boot_us + (uint64_t)update_every * 750000;
        wait = update_every * 1000;
        if (v->scan.revision != p->summary_revision || v->scan_expired) {
            if (now.boot_us >= due)
                summary(p);
            else
                wait = (int)((due - now.boot_us + 999) / 1000);
        }
        pthread_mutex_lock(&report_lock);
        latest = *r;
        pthread_mutex_unlock(&report_lock);
    }
    return NULL;
}

bool jvm_publisher_start(JVM_SUPERVISOR *supervisor) {
    PUBLISHER *p = calloc(1, sizeof(*p));
    if (!p)
        return false;
    p->supervisor = supervisor;
    p->report.boot_s = os_boottime();
    ND_UUID id = os_boot_id();
    if (!UUIDiszero(id))
        uuid_unparse_lower_compact(id.uuid, p->boot);
    struct stat st;
    p->pipe = !fstat(STDOUT_FILENO, &st) && S_ISFIFO(st.st_mode);
    p->stop = eventfd(0, EFD_CLOEXEC | EFD_NONBLOCK);
    if (p->stop >= 0 && !pthread_create(&p->thread, NULL, publish, p)) {
        publisher = p;
        return true;
    }
    if (p->stop >= 0)
        close(p->stop);
    free(p);
    return false;
}

void jvm_publisher_stop(void) {
    if (!publisher)
        return;
    while (eventfd_write(publisher->stop, 1) && errno == EINTR) {}
    pthread_join(publisher->thread, NULL);
    close(publisher->stop);
    free(publisher);
    publisher = NULL;
}
