// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "supervisor.h"
#include "broker.h"

#include <errno.h>
#include <limits.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdlib.h>
#include <string.h>
#include <sys/eventfd.h>
#include <sys/random.h>
#include <sys/socket.h>
#include <unistd.h>

#define WORKERS 2U
#define JOB_LIMIT_US 350000U
#define START_LIMIT_US 1000000U
#define INITIAL_BACKOFF_US 100000U
#define MAX_BACKOFF_US 5000000U

typedef struct {
    JVM_PAIR pair;
    JVM_JOB job;
    bool ready, busy;
    uint64_t deadline, retry, backoff;
} WORKER;

struct jvm_supervisor {
    pthread_t thread;
    pthread_mutex_t lock; // inventory and failure totals, never held over a child operation
    bool stop;
    int wake, events;
    JVM_CACHE *cache;
    uint64_t producer;
    JVM_INVENTORY inventory;
    JVM_READER_FAILURES failures;

    // Supervisor thread only.
    char reader[PATH_MAX];
    uint64_t generation, revision, valid_until, interval;
    bool idle, online, failed, incompatible;
    size_t count, next;
    JVM_OWNER queue[JVM_CACHE_MAX];
    WORKER workers[WORKERS];
};

int jvm_supervisor_events(JVM_SUPERVISOR *s) {
    return s ? s->events : -1;
}

static void notify(int fd) {
    uint64_t one = 1;
    ssize_t n;
    do {
        n = write(fd, &one, sizeof(one));
    } while (n < 0 && errno == EINTR);
}

bool jvm_supervisor_submit(JVM_SUPERVISOR *s, const JVM_INVENTORY *input) {
    if (!s)
        return false;
    JVM_SCAN scan = input->scan;
    scan.producer = s->producer;
    pthread_mutex_lock(&s->lock);
    bool ok = !s->stop && jvm_cache_scan(s->cache, scan, input->owners, input->roles);
    if (ok)
        s->inventory = *input;
    pthread_mutex_unlock(&s->lock);
    if (ok)
        notify(s->wake);
    return ok;
}

bool jvm_supervisor_view(JVM_SUPERVISOR *s, JVM_DISCOVERY *out) {
    if (!s)
        return false;
    pthread_mutex_lock(&s->lock);
    JVM_TIME now;
    if (!jvm_time_now(&now)) {
        pthread_mutex_unlock(&s->lock);
        return false;
    }
    jvm_cache_view(s->cache, now.boot_us, &out->view);
    out->excluded = s->inventory.excluded;
    out->idle = s->inventory.idle;
    out->failures = s->failures;
    for (size_t i = 0; i < out->view.count; i++) {
        JVM_ROW *r = &out->view.rows[i];
        out->roles[i] = (JVM_ROLE){0};
        if (r->confirmed)
            for (size_t j = 0; j < s->inventory.scan.count; j++)
                if (r->owner.pid == s->inventory.owners[j].pid) {
                    out->roles[i] = s->inventory.roles[j];
                    break;
                }
    }
    pthread_mutex_unlock(&s->lock);
    return true;
}

bool jvm_supervisor_current(JVM_SUPERVISOR *s, const JVM_REPLY *sample) {
    JVM_TIME now;
    return s && jvm_time_now(&now) && jvm_cache_current(s->cache, sample, now.boot_us);
}

static bool refresh(JVM_SUPERVISOR *s) {
    pthread_mutex_lock(&s->lock);
    const JVM_INVENTORY *in = &s->inventory;
    if (in->scan.revision != s->revision) {
        s->revision = in->scan.revision;
        s->valid_until = in->scan.boot_us + jvm_lifetime_us(s->interval);
        s->next = 0;
        s->count = in->scan.count;
        // Move the first chance at a worker between scans, even when both previously timed out.
        for (size_t i = 0; i < s->count; i++)
            s->queue[i] = in->owners[(i + s->revision - 1) % s->count];
    }
    bool run = !s->stop;
    bool becoming_idle = !s->idle && in->idle;
    s->idle = in->idle;
    if (becoming_idle)
        jvm_cache_reader(s->cache, s->generation, JVM_READER_OFFLINE);
    pthread_mutex_unlock(&s->lock);

    if (becoming_idle) {
        s->online = s->failed = s->incompatible = false;
        for (size_t i = 0; i < WORKERS; i++) {
            WORKER *w = &s->workers[i];
            w->ready = false;
            w->retry = 0;
            w->backoff = INITIAL_BACKOFF_US;
            // Keep any reservation until maintain() has reaped both children.
            jvm_pair_stop(&w->pair);
        }
    }
    return run;
}

static void retire(JVM_SUPERVISOR *s, WORKER *w, uint64_t now, JVM_ATTEMPT reason) {
    s->failed = true;
    // A shutdown signal or later reap is a consequence, not another failure.
    pthread_mutex_lock(&s->lock);
    if (reason == JVM_EXPIRED)
        s->failures.timeouts++;
    else if (!w->ready)
        s->failures.startup++;
    else if (reason == JVM_WORKER_EXIT)
        s->failures.exits++;
    else if (reason == JVM_BAD_RESULT)
        s->failures.invalid_replies++;
    else
        s->failures.transport++;
    if (w->busy)
        jvm_cache_fail(s->cache, &w->job, reason);
    pthread_mutex_unlock(&s->lock);
    // The failed cache ticket is disposable. The worker's physical reservation survives
    // until both children exit, even if discovery evicts and re-admits the owner.
    w->ready = false;
    jvm_pair_stop(&w->pair);
    w->retry = now + w->backoff;
    if (w->backoff < MAX_BACKOFF_US / 2)
        w->backoff *= 2;
    else
        w->backoff = MAX_BACKOFF_US;
}

// Poll time can predate a scheduling delay or work on the other pair.
static bool response_in_time(JVM_SUPERVISOR *s, WORKER *w, JVM_TIME *now) {
    JVM_TIME received;
    if (!jvm_time_now(&received)) {
        retire(s, w, now->boot_us, JVM_CHANNEL_ERROR);
        return false;
    }
    *now = received;
    if (received.boot_us > w->deadline) {
        retire(s, w, received.boot_us, JVM_EXPIRED);
        return false;
    }
    return true;
}

static void receive_hello(JVM_SUPERVISOR *s, WORKER *w, JVM_TIME now) {
    uint64_t hello;
    ssize_t n = recv(w->pair.control, &hello, sizeof(hello), MSG_TRUNC);
    if (!response_in_time(s, w, &now))
        return;
    if (n == sizeof(hello)) {
        if (hello == JVM_READER_HELLO) {
            w->ready = true;
            return;
        }
        s->incompatible = true;
    }
    retire(s, w, now.boot_us, JVM_CHANNEL_ERROR);
}

static void receive_result(JVM_SUPERVISOR *s, WORKER *w, JVM_TIME now) {
    int fd = w->pair.control;
    if (!w->ready) {
        receive_hello(s, w, now);
        return;
    }

    bool exited = !w->pair.broker || !w->pair.decoder;
    JVM_COMPLETION result;
    ssize_t n = recv(fd, &result, sizeof(result), MSG_TRUNC);
    int error = errno;
    if (w->busy && !response_in_time(s, w, &now))
        return;
    if (n <= 0) {
        JVM_ATTEMPT reason = n < 0 && !exited ? jvm_channel_failure(jvm_io_error(error)) : JVM_WORKER_EXIT;
        retire(s, w, now.boot_us, reason);
        return;
    }
    if (!w->busy || n != sizeof(result) || !jvm_job_equal(&result.reply.job, &w->job)) {
        retire(s, w, now.boot_us, JVM_BAD_RESULT);
        return;
    }
    if (jvm_pair_failed(result.result)) {
        retire(s, w, now.boot_us, result.result);
        return;
    }
    if (exited) {
        retire(s, w, now.boot_us, JVM_WORKER_EXIT);
        return;
    }
    if (result.result == JVM_ACCEPTED) {
        // Discovery can submit a newer scan while we receive the reply. Sample the
        // receipt clock under the same lock as submission, without holding it over I/O.
        pthread_mutex_lock(&s->lock);
        JVM_TIME received;
        bool timed = jvm_time_now(&received);
        bool expired = timed && received.boot_us > w->deadline;
        if (timed && !expired)
            jvm_cache_finish(s->cache, &result.reply, received);
        pthread_mutex_unlock(&s->lock);
        if (!timed || expired) {
            retire(s, w, timed ? received.boot_us : now.boot_us, expired ? JVM_EXPIRED : JVM_CHANNEL_ERROR);
            return;
        }
        w->backoff = INITIAL_BACKOFF_US;
    }
    else
        jvm_cache_fail(s->cache, &w->job, result.result);
    w->busy = false;
}

static void maintain(JVM_SUPERVISOR *s, WORKER *w, short events, JVM_TIME now) {
    if (w->pair.control >= 0) {
        if ((!w->ready || w->busy) && now.boot_us > w->deadline)
            retire(s, w, now.boot_us, JVM_EXPIRED);
        else if (events)
            receive_result(s, w, now);
        else {
            jvm_pair_reaped(&w->pair);
            if (!w->pair.broker || !w->pair.decoder) {
                // A broker can send its failure and exit between poll and waitpid.
                if (w->busy)
                    receive_result(s, w, now);
                else
                    retire(s, w, now.boot_us, JVM_WORKER_EXIT);
            }
        }
    }

    if (w->pair.control >= 0 || !jvm_pair_reaped(&w->pair))
        return;
    w->busy = false;
    if (now.boot_us >= w->retry && s->next < s->count && now.boot_us <= s->valid_until) {
        if (jvm_pair_start(&w->pair, s->reader))
            w->deadline = now.boot_us + START_LIMIT_US;
        else
            retire(s, w, now.boot_us, JVM_CHANNEL_ERROR);
    }
}

static bool reserved_by_worker(const JVM_SUPERVISOR *s, JVM_OWNER owner) {
    for (size_t i = 0; i < WORKERS; i++) {
        const WORKER *w = &s->workers[i];
        if (w->busy && jvm_same_owner(w->job.owner, owner))
            return true;
    }
    return false;
}

static void dispatch(JVM_SUPERVISOR *s, WORKER *w) {
    while (w->ready && !w->busy && s->next < s->count) {
        JVM_TIME now;
        if (!jvm_time_now(&now) || now.boot_us > s->valid_until)
            return;
        JVM_OWNER owner = s->queue[s->next++];
        if (reserved_by_worker(s, owner))
            continue;
        pthread_mutex_lock(&s->lock);
        bool reserved = s->revision == s->inventory.scan.revision && !s->stop &&
                        jvm_cache_begin(s->cache, owner, now, &w->job);
        pthread_mutex_unlock(&s->lock);
        if (!reserved)
            continue;
        w->busy = true;
        w->deadline = now.boot_us + JOB_LIMIT_US;
        ssize_t n = send(w->pair.control, &w->job, sizeof(w->job), MSG_NOSIGNAL);
        if (n != sizeof(w->job))
            retire(s, w, now.boot_us, n < 0 ? jvm_channel_failure(jvm_io_error(errno)) : JVM_CHANNEL_ERROR);
    }
}

static void update_reader_state(JVM_SUPERVISOR *s, bool ready) {
    if (ready && !s->online) {
        s->online = jvm_cache_reader(s->cache, ++s->generation, JVM_READER_ONLINE);
    }
    else if (!ready && (s->online || s->failed)) {
        if (!s->online)
            s->generation++;
        jvm_cache_reader(s->cache, s->generation, s->incompatible ? JVM_READER_INCOMPATIBLE : JVM_READER_LOST);
        s->online = false;
    }
}

static void stop_workers(JVM_SUPERVISOR *s) {
    jvm_cache_shutdown(s->cache);
    for (size_t i = 0; i < WORKERS; i++)
        jvm_pair_stop(&s->workers[i].pair);
    // A task stuck in a filesystem cannot hold up the ordinary plugin's exit.
    for (unsigned attempt = 0; attempt < 20; attempt++) {
        bool done = true;
        for (size_t i = 0; i < WORKERS; i++)
            if (!jvm_pair_reaped(&s->workers[i].pair))
                done = false;
        if (done)
            break;
        poll(NULL, 0, 5);
    }
}

static void *supervise(void *arg) {
    JVM_SUPERVISOR *s = arg;
    struct pollfd fds[WORKERS + 1] = {{.fd = s->wake, .events = POLLIN}};
    while (refresh(s)) {
        bool active = s->next < s->count;
        for (size_t i = 0; i < WORKERS; i++) {
            JVM_PAIR *pair = &s->workers[i].pair;
            fds[i + 1] = (struct pollfd){.fd = pair->control, .events = POLLIN};
            active = active || s->workers[i].busy || (!s->workers[i].ready && (pair->broker || pair->decoder));
        }
        // Idle pairs report peer loss through socket hangup. No background timer on quiet hosts.
        int n = poll(fds, WORKERS + 1, active ? 25 : -1);
        if (n < 0 && errno == EINTR)
            continue;
        JVM_TIME now;
        if (n < 0 || !jvm_time_now(&now))
            break;
        if (fds[0].revents) {
            uint64_t value;
            if (read(s->wake, &value, sizeof(value)) < 0 && errno != EAGAIN && errno != EINTR)
                break;
            if (!refresh(s))
                break;
        }

        if (now.boot_us > s->valid_until)
            s->next = s->count;

        bool changed = fds[0].revents != 0;
        bool ready = false;
        for (size_t i = 0; i < WORKERS; i++) {
            WORKER *w = &s->workers[i];
            changed = changed || fds[i + 1].revents ||
                      (w->pair.control >= 0 && (!w->ready || w->busy) && now.boot_us > w->deadline);
            maintain(s, w, fds[i + 1].revents, now);
            ready = ready || w->ready;
        }
        update_reader_state(s, ready);
        changed = changed || s->failed;
        s->failed = s->incompatible = false;
        for (size_t i = 0; i < WORKERS; i++)
            dispatch(s, &s->workers[i]);
        if (changed)
            notify(s->events);
    }

    stop_workers(s);
    return NULL;
}

JVM_SUPERVISOR *jvm_supervisor_start(bool enabled, uint64_t interval_us) {
    struct sigaction action;
    if (!enabled || !getuid() || !getgid() || sigaction(SIGCHLD, NULL, &action) ||
        action.sa_handler != SIG_DFL || (action.sa_flags & SA_NOCLDWAIT))
        return NULL;
    JVM_SUPERVISOR *s = calloc(1, sizeof(*s));
    if (!s)
        return NULL;
    const char name[] = "apps-jvm-reader";
    ssize_t n = readlink("/proc/self/exe", s->reader, sizeof(s->reader) - sizeof(name));
    if (n <= 0 || (size_t)n >= sizeof(s->reader) - sizeof(name) || !strrchr(s->reader, '/') ||
        getrandom(&s->producer, sizeof(s->producer), GRND_NONBLOCK) != sizeof(s->producer))
        goto fail;
    memcpy(strrchr(s->reader, '/') + 1, name, sizeof(name));
    s->interval = interval_us;
    s->cache = jvm_cache_create(s->producer, JVM_CACHE_MAX, interval_us);
    if (!s->cache)
        goto fail;
    s->wake = eventfd(0, EFD_CLOEXEC | EFD_NONBLOCK);
    s->events = eventfd(0, EFD_CLOEXEC | EFD_NONBLOCK);
    if (s->wake < 0 || s->events < 0 || pthread_mutex_init(&s->lock, NULL))
        goto fail;
    for (size_t i = 0; i < WORKERS; i++) {
        s->workers[i].pair.control = -1;
        s->workers[i].backoff = INITIAL_BACKOFF_US;
    }
    if (!pthread_create(&s->thread, NULL, supervise, s))
        return s;
    pthread_mutex_destroy(&s->lock);
fail:
    if (s->cache) {
        if (s->events >= 0)
            close(s->events);
        if (s->wake >= 0)
            close(s->wake);
        jvm_cache_destroy(s->cache);
    }
    free(s);
    return NULL;
}

void jvm_supervisor_stop(JVM_SUPERVISOR *s) {
    if (!s)
        return;
    pthread_mutex_lock(&s->lock);
    s->stop = true;
    pthread_mutex_unlock(&s->lock);
    notify(s->wake);
    pthread_join(s->thread, NULL);
    close(s->wake);
    close(s->events);
    jvm_cache_destroy(s->cache);
    pthread_mutex_destroy(&s->lock);
    free(s);
}
