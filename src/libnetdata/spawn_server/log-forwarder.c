// SPDX-License-Identifier: GPL-3.0-or-later

#include "../libnetdata.h"
#include "log-forwarder.h"

// Locking rule: lf->spinlock protects only the entries list, the entries' `delete` flags, `running` and `wakers`.
// Nothing that can block (read, write, close, nd_log) runs while it is held: the spawn server calls add/del from
// plugin, health and analytics threads, and a stalled pipe or log sink under the lock used to stall all of them.
//
// Ownership: the worker thread alone reads entry fds, owns their buffers, and closes and frees entries. Other threads
// only add entries and flag them for deletion, so an entry the worker took from the list stays valid while the worker
// uses it without the lock.

typedef struct LOG_FORWARDER_ENTRY {
    int fd;
    LOG_FORWARDER_TOKEN token;
    char *cmd;                  // immutable after add
    pid_t pid;                  // immutable after add
    BUFFER *wb;                 // worker only
    bool delete;                // under lf->spinlock

    struct LOG_FORWARDER_ENTRY *prev;
    struct LOG_FORWARDER_ENTRY *next;
} LOG_FORWARDER_ENTRY;

typedef struct LOG_FORWARDER {
    LOG_FORWARDER_ENTRY *entries;
    ND_THREAD *thread;
    SPINLOCK spinlock;
    int pipe_fds[2];            // notification pipe, both ends non-blocking
    LOG_FORWARDER_TOKEN next_token;
    size_t wakers;              // threads between deciding to wake the worker and finishing the write
    bool running;               // cleared by stop() or by the worker when it exits
    volatile bool initialized;  // Thread has fully initialized (atomic)
} LOG_FORWARDER;

static void log_forwarder_thread_func(void *arg);

static inline size_t log_forwarder_max_pfds(void) {
    size_t max_nfds = SIZE_MAX / sizeof(struct pollfd);
    size_t max_poll_nfds = (size_t)(nfds_t)-1;

    if(max_poll_nfds < max_nfds)
        max_nfds = max_poll_nfds;

    return max_nfds;
}

// --------------------------------------------------------------------------------------------------------------------
// helper functions

static inline LOG_FORWARDER_ENTRY *log_forwarder_find_entry_unsafe(LOG_FORWARDER *lf, LOG_FORWARDER_TOKEN token) {
    for (LOG_FORWARDER_ENTRY *entry = lf->entries; entry; entry = entry->next) {
        if (entry->token == token)
            return entry;
    }

    return NULL;
}

static inline LOG_FORWARDER_TOKEN log_forwarder_next_token_unsafe(LOG_FORWARDER *lf) {
    LOG_FORWARDER_TOKEN token = lf->next_token++;
    if(unlikely(token == LOG_FORWARDER_TOKEN_NONE))
        token = lf->next_token++;

    return token;
}

// Called with the lock held, after deciding to wake the worker: registers the caller as a waker, so that stop()
// does not close the pipe or free lf before the caller's write (done after unlocking) has finished.
static inline void log_forwarder_waker_enter_unsafe(LOG_FORWARDER *lf) {
    lf->wakers++;
}

// Called without the lock. The write end is non-blocking: EAGAIN means the pipe already holds unread bytes,
// so the worker will wake anyway. Retries EINTR only.
static void log_forwarder_waker_write_and_exit(LOG_FORWARDER *lf) {
    char ch = 0;
    ssize_t bytes_written;
    do {
        bytes_written = write(lf->pipe_fds[PIPE_WRITE], &ch, 1);
    } while(bytes_written == -1 && errno == EINTR);

    int err = (bytes_written == -1) ? errno : 0;

    spinlock_lock(&lf->spinlock);
    lf->wakers--;
    spinlock_unlock(&lf->spinlock);
    // lf may be freed from here on

    // EPIPE: the worker has exited and closed the read end; nothing left to wake
    if (bytes_written != 1 && err != EAGAIN && err != EWOULDBLOCK && err != EPIPE)
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "Log forwarder: Failed to write to notification pipe");
}

static inline void mark_all_entries_for_deletion_unsafe(LOG_FORWARDER *lf) {
    for(LOG_FORWARDER_ENTRY *entry = lf->entries; entry ;entry = entry->next)
        entry->delete = true;
}

// --------------------------------------------------------------------------------------------------------------------
// starting / stopping

LOG_FORWARDER *log_forwarder_start(void) {
    LOG_FORWARDER *lf = callocz(1, sizeof(LOG_FORWARDER));

    spinlock_init(&lf->spinlock);
    if (pipe(lf->pipe_fds) != 0) {
        freez(lf);
        return NULL;
    }

    // neither end may block: the worker drains until EAGAIN, and wakers must never wait on a full pipe
    if(sock_setnonblock(lf->pipe_fds[PIPE_READ], true) != 1 || sock_setnonblock(lf->pipe_fds[PIPE_WRITE], true) != 1)
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "Log forwarder: Failed to set non-blocking mode");

    lf->running = true;
    lf->next_token = LOG_FORWARDER_TOKEN_NONE + 1;
    __atomic_store_n(&lf->initialized, false, __ATOMIC_RELEASE);

    // joined only by log_forwarder_stop(), which owns the handle
    lf->thread = nd_thread_create("log-fw", NETDATA_THREAD_OPTION_MANUAL_JOIN, log_forwarder_thread_func, lf);

    if(!lf->thread) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "Log forwarder: nd_thread_create() failed!");
        close(lf->pipe_fds[PIPE_READ]);
        close(lf->pipe_fds[PIPE_WRITE]);
        freez(lf);
        return NULL;
    }

    // Wait for the thread to signal it's initialized
    size_t retries = 0;
    while (!__atomic_load_n(&lf->initialized, __ATOMIC_ACQUIRE) && retries < 100) { // 100 * 10ms = 1 second max
        sleep_usec(10 * USEC_PER_MS); // 1ms
        retries++;
    }

    if (!__atomic_load_n(&lf->initialized, __ATOMIC_ACQUIRE))
        nd_log(NDLS_COLLECTORS, NDLP_WARNING, "Log forwarder: thread initialization timeout");

    return lf;
}

void log_forwarder_stop(LOG_FORWARDER *lf) {
    if(!lf)
        return;

    // Signal the thread to stop (it may have stopped on its own already)
    spinlock_lock(&lf->spinlock);
    lf->running = false;
    mark_all_entries_for_deletion_unsafe(lf);
    log_forwarder_waker_enter_unsafe(lf);
    spinlock_unlock(&lf->spinlock);

    // Wake up the thread (don't close the pipe yet - let the thread clean up)
    log_forwarder_waker_write_and_exit(lf);

    // Wait for the thread to finish
    // Note: nd_thread_join() handles the Windows/MSYS2 EINVAL case internally
    int join_result = nd_thread_join(lf->thread);
    lf->thread = NULL;
    if(join_result != 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "Log forwarder: nd_thread_join() failed with error %d; leaking state to avoid racing a live worker",
               join_result);
        return;
    }

    // running is false, so no new waker can enter; wait for the ones already writing
    while(true) {
        spinlock_lock(&lf->spinlock);
        size_t wakers = lf->wakers;
        spinlock_unlock(&lf->spinlock);

        if(!wakers)
            break;

        sleep_usec(1 * USEC_PER_MS);
    }

    close(lf->pipe_fds[PIPE_WRITE]);
    freez(lf);
}

// --------------------------------------------------------------------------------------------------------------------
// managing entries

LOG_FORWARDER_TOKEN log_forwarder_add_fd(LOG_FORWARDER *lf, int fd, const char *cmd, pid_t pid) {
    if(!lf || fd < 0) return LOG_FORWARDER_TOKEN_NONE;

    // the worker must never block on it
    if(sock_setnonblock(fd, true) != 1)
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "Log forwarder: Failed to set non-blocking mode on fd %d", fd);

    LOG_FORWARDER_ENTRY *entry = callocz(1, sizeof(LOG_FORWARDER_ENTRY));
    entry->fd = fd;
    entry->cmd = (cmd && *cmd) ? strdupz(cmd) : NULL;
    entry->pid = pid;
    entry->delete = false;
    entry->wb = buffer_create(0, NULL);

    spinlock_lock(&lf->spinlock);

    if(!lf->running) {
        spinlock_unlock(&lf->spinlock);
        buffer_free(entry->wb);
        freez(entry->cmd);
        freez(entry);
        return LOG_FORWARDER_TOKEN_NONE;
    }

    LOG_FORWARDER_TOKEN token = log_forwarder_next_token_unsafe(lf);
    entry->token = token;

    // Append to the entries list
    DOUBLE_LINKED_LIST_PREPEND_ITEM_UNSAFE(lf->entries, entry, prev, next);

    log_forwarder_waker_enter_unsafe(lf);
    spinlock_unlock(&lf->spinlock);

    log_forwarder_waker_write_and_exit(lf);

    return token;
}

bool log_forwarder_del_and_close_token(LOG_FORWARDER *lf, LOG_FORWARDER_TOKEN token) {
    if(!lf || token == LOG_FORWARDER_TOKEN_NONE) return false;

    bool ret = false;

    spinlock_lock(&lf->spinlock);

    if(lf->running) {
        LOG_FORWARDER_ENTRY *entry = log_forwarder_find_entry_unsafe(lf, token);
        if(entry && !entry->delete) {
            entry->delete = true;
            log_forwarder_waker_enter_unsafe(lf);
            ret = true;
        }
    }

    spinlock_unlock(&lf->spinlock);

    if(ret)
        log_forwarder_waker_write_and_exit(lf);

    return ret;
}

// --------------------------------------------------------------------------------------------------------------------
// log forwarder thread

static inline void log_forwarder_log(LOG_FORWARDER_ENTRY *entry, const char *msg) {
    if(!msg || !*msg || !entry) return;

    const char *s = msg;
    while(*s && isspace((uint8_t)*s)) s++;
    if(*s == '\0') return; // do not log empty lines

    ND_LOG_STACK lgs[] = {
            ND_LOG_FIELD_TXT(NDF_SYSLOG_IDENTIFIER, entry->cmd ? entry->cmd : "unknown"),
            ND_LOG_FIELD_I64(NDF_TID, entry->pid),
            ND_LOG_FIELD_END(),
    };
    ND_LOG_STACK_PUSH(lgs);

    nd_log(NDLS_COLLECTORS, NDLP_WARNING, "STDERR: %s", msg);
}

// Worker only, without the lock: log what is left in the buffer, close the fd, free the entry.
static void log_forwarder_retire_entries(LOG_FORWARDER_ENTRY *gone) {
    while(gone) {
        LOG_FORWARDER_ENTRY *next = gone->next;

        if (gone->wb && buffer_strlen(gone->wb))
            // there is something not logged in it - log it
            log_forwarder_log(gone, buffer_tostring(gone->wb));

        buffer_free(gone->wb);
        freez(gone->cmd);
        close(gone->fd);
        freez(gone);

        gone = next;
    }
}

// Worker only, with the lock: move the entries flagged for deletion to a private list, to be retired after unlocking.
// Returns the number of entries still active.
static size_t log_forwarder_detach_deleted_unsafe(LOG_FORWARDER *lf, LOG_FORWARDER_ENTRY **gone) {
    size_t entries = 0;

    LOG_FORWARDER_ENTRY *entry = lf->entries;
    while(entry) {
        LOG_FORWARDER_ENTRY *next = entry->next;

        if(entry->delete) {
            DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(lf->entries, entry, prev, next);
            entry->prev = NULL;
            entry->next = *gone;
            *gone = entry;
        }
        else
            entries++;

        entry = next;
    }

    return entries;
}

// Read what is available on one entry, log the complete lines. Returns false on EOF or a hard error.
static bool log_forwarder_read_entry(LOG_FORWARDER_ENTRY *entry) {
    BUFFER *wb = entry->wb;
    buffer_need_bytes(wb, 1024);

    bool alive = true;
    ssize_t bytes_read = read(entry->fd, &wb->buffer[wb->len], wb->size - wb->len - 1);
    if(bytes_read > 0)
        wb->len += bytes_read;
    else if(bytes_read == 0 || (errno != EINTR && errno != EAGAIN && errno != EWOULDBLOCK))
        // EOF or error
        alive = false;

    // log as many lines are they have been received
    char *start = (char *)buffer_tostring(wb);
    char *newline = strchr(start, '\n');
    while(newline) {
        *newline = '\0';
        log_forwarder_log(entry, start);

        start = ++newline;
        newline = strchr(newline, '\n');
    }

    if(start != wb->buffer) {
        wb->len = strlen(start);
        if (wb->len)
            memmove(wb->buffer, start, wb->len);
    }

    return alive;
}

static void log_forwarder_thread_func(void *arg) {
    LOG_FORWARDER *lf = (LOG_FORWARDER *)arg;
    struct pollfd *pfds = NULL;
    LOG_FORWARDER_ENTRY **polled = NULL;
    size_t capacity = 0;
    const size_t max_pfds __maybe_unused = log_forwarder_max_pfds();

    while (1) {
        LOG_FORWARDER_ENTRY *gone = NULL;
        size_t nfds;
        bool running;

        // detach the deleted entries and snapshot the rest; grow the arrays without holding the lock
        while(1) {
            spinlock_lock(&lf->spinlock);

            // Signal initialization on first iteration after acquiring spinlock
            // This ensures the thread is truly ready and in its main loop
            if(!__atomic_load_n(&lf->initialized, __ATOMIC_ACQUIRE))
                __atomic_store_n(&lf->initialized, true, __ATOMIC_RELEASE);

            running = lf->running;
            size_t entries = log_forwarder_detach_deleted_unsafe(lf, &gone);
            internal_fatal(entries > max_pfds - 1,
                           "Log forwarder: too many file descriptors to poll (%zu > %zu)",
                           entries + 1, max_pfds);
            nfds = 1 + entries;

            if(!running || nfds <= capacity)
                break; // keep the lock

            spinlock_unlock(&lf->spinlock);

            size_t new_capacity = capacity ? capacity : 1;
            while (new_capacity < nfds) {
                internal_fatal(new_capacity > max_pfds / 2,
                               "Log forwarder: pollfd capacity overflow while growing to %zu fds",
                               nfds);
                new_capacity *= 2;
            }

            // Reuse the arrays across iterations to avoid heap churn in the worker loop.
            pfds = reallocz(pfds, new_capacity * sizeof(*pfds));
            polled = reallocz(polled, new_capacity * sizeof(*polled));
            capacity = new_capacity;
        }

        if (!running) {
            spinlock_unlock(&lf->spinlock);
            log_forwarder_retire_entries(gone);
            break;
        }

        // First, the notification pipe
        pfds[0].fd = lf->pipe_fds[PIPE_READ];
        pfds[0].events = POLLIN;
        pfds[0].revents = 0;
        polled[0] = NULL;

        size_t idx = 1;
        for(LOG_FORWARDER_ENTRY *entry = lf->entries; entry ; entry = entry->next, idx++) {
            pfds[idx].fd = entry->fd;
            pfds[idx].events = POLLIN;
            pfds[idx].revents = 0;
            polled[idx] = entry;
        }

        spinlock_unlock(&lf->spinlock);

        log_forwarder_retire_entries(gone);

        int timeout = 200; // 200ms
        int ret = poll(pfds, nfds, timeout);

        if (ret > 0) {
            // Check the notification pipe
            if (pfds[0].revents & (POLLERR | POLLHUP | POLLNVAL)) {
                // Pipe error - check if we should exit
                spinlock_lock(&lf->spinlock);
                bool should_exit = !lf->running;
                spinlock_unlock(&lf->spinlock);

                if (should_exit) {
                    // Expected during shutdown
                    break;
                }

                nd_log(NDLS_COLLECTORS, NDLP_ERR,
                       "Log forwarder: pipe error (revents=0x%x) but still running",
                       (unsigned int) pfds[0].revents);
            }

            if (pfds[0].revents & POLLIN) {
                // Read and discard everything queued; wake-ups carry no data
                char buf[256];
                ssize_t bytes_read;
                while((bytes_read = read(lf->pipe_fds[PIPE_READ], buf, sizeof(buf))) > 0)
                    ;

                if (bytes_read == -1 && errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
                    nd_log(NDLS_COLLECTORS, NDLP_ERR, "Log forwarder: Failed to read from notification pipe");
                    break;
                }
            }

            // read the entries without the lock; only this thread frees them
            for(size_t i = 1; i < nfds; i++) {
                LOG_FORWARDER_ENTRY *entry = polled[i];
                short revents = pfds[i].revents;
                bool alive = true;

                if (revents & POLLIN)
                    alive = log_forwarder_read_entry(entry);
                else if (revents & (POLLERR | POLLHUP | POLLNVAL))
                    alive = false;

                if (!alive) {
                    spinlock_lock(&lf->spinlock);
                    entry->delete = true;
                    spinlock_unlock(&lf->spinlock);
                }
            }
        }
        else if (ret == 0) {
            // Timeout, nothing to do
            continue;

        }
        else if (errno != EINTR)
            nd_log(NDLS_COLLECTORS, NDLP_ERR, "Log forwarder: poll() error");
    }

    freez(pfds);
    freez(polled);

    // stop accepting entries (add_fd now refuses them) and retire the ones left
    LOG_FORWARDER_ENTRY *gone = NULL;
    spinlock_lock(&lf->spinlock);
    lf->running = false;
    mark_all_entries_for_deletion_unsafe(lf);
    log_forwarder_detach_deleted_unsafe(lf, &gone);
    spinlock_unlock(&lf->spinlock);

    log_forwarder_retire_entries(gone);
    close(lf->pipe_fds[PIPE_READ]);
}

// --------------------------------------------------------------------------------------------------------------------
// unittest

// Collector logs go to stderr before nd_log is initialized (the -W path), so the test points fd 2 at a pipe it
// controls: full to stall the log sink, drained to capture what the forwarder logged.

#define LOGFW_UT_ADD(lf, fd, cmd, pid) log_forwarder_add_fd(lf, fd, cmd, pid)

struct logfw_ut_capture {
    int fd;                     // read end of the pipe now at fd 2
    bool stop;
    SPINLOCK spinlock;
    BUFFER *wb;
};

static void logfw_ut_capture_thread(void *arg) {
    struct logfw_ut_capture *c = arg;
    char buf[4096];

    while(!__atomic_load_n(&c->stop, __ATOMIC_ACQUIRE)) {
        ssize_t n = read(c->fd, buf, sizeof(buf));
        if(n > 0) {
            spinlock_lock(&c->spinlock);
            buffer_fast_strcat(c->wb, buf, n);
            spinlock_unlock(&c->spinlock);
        }
        else
            sleep_usec(5 * USEC_PER_MS);
    }
}

static bool logfw_ut_captured(struct logfw_ut_capture *c, const char *needle) {
    spinlock_lock(&c->spinlock);
    bool found = strstr(buffer_tostring(c->wb), needle) != NULL;
    spinlock_unlock(&c->spinlock);
    return found;
}

struct logfw_ut_caller {
    LOG_FORWARDER *lf;
    LOG_FORWARDER_TOKEN del_token;
    int add_fd;
    LOG_FORWARDER_TOKEN added;
    bool done;
};

static void logfw_ut_caller_thread(void *arg) {
    struct logfw_ut_caller *c = arg;
    c->added = LOGFW_UT_ADD(c->lf, c->add_fd, "logfw-ut-2", 4343);
    log_forwarder_del_and_close_token(c->lf, c->del_token);
    __atomic_store_n(&c->done, true, __ATOMIC_RELEASE);
}

static bool logfw_ut_wait(bool *flag, usec_t timeout_ut) {
    usec_t until = now_monotonic_usec() + timeout_ut;
    while(!__atomic_load_n(flag, __ATOMIC_ACQUIRE) && now_monotonic_usec() < until)
        sleep_usec(10 * USEC_PER_MS);
    return __atomic_load_n(flag, __ATOMIC_ACQUIRE);
}

int log_forwarder_unittest(void) {
    int errors = 0;
    int out = dup(STDERR_FILENO);      // the test reports here
    int sink[2], c1[2], c2[2];

    if(out == -1 || pipe(sink) == -1 || pipe(c1) == -1 || pipe(c2) == -1) {
        fprintf(stderr, "logfw unittest: cannot create pipes\n");
        return 1;
    }

    // 1. a stalled log sink must not stall the callers

    // fill the sink pipe, then make it the (blocking) stderr
    sock_setnonblock(sink[PIPE_WRITE], true);
    char junk[4096];
    memset(junk, 'x', sizeof(junk));
    while(write(sink[PIPE_WRITE], junk, sizeof(junk)) > 0) ;
    while(write(sink[PIPE_WRITE], junk, 1) > 0) ;
    sock_setnonblock(sink[PIPE_WRITE], false);
    sock_setnonblock(sink[PIPE_READ], true);
    dup2(sink[PIPE_WRITE], STDERR_FILENO);

    LOG_FORWARDER *lf = log_forwarder_start();
    LOG_FORWARDER_TOKEN t1 = LOGFW_UT_ADD(lf, c1[PIPE_READ], "logfw-ut-1", 4242);

    // the worker reads this line and blocks writing it to the full sink
    if(write(c1[PIPE_WRITE], "logfw-ut-stall\n", 15) != 15)
        dprintf(out, "logfw unittest: write failed\n");
    sleep_usec(500 * USEC_PER_MS);

    struct logfw_ut_caller caller = { .lf = lf, .del_token = t1, .add_fd = c2[PIPE_READ] };
    ND_THREAD *caller_thread = nd_thread_create("logfw-ut-call", NETDATA_THREAD_OPTION_MANUAL_JOIN, logfw_ut_caller_thread, &caller);

    bool returned = logfw_ut_wait(&caller.done, 3 * USEC_PER_SEC);
    dprintf(out, "logfw unittest: add + del while the log sink is stalled: %s\n",
            returned ? "returned (OK)" : "BLOCKED for 3s (FAILED)");
    if(!returned) errors++;

    // release the sink and capture everything from now on
    struct logfw_ut_capture cap = { .fd = sink[PIPE_READ], .wb = buffer_create(0, NULL) };
    spinlock_init(&cap.spinlock);
    ND_THREAD *cap_thread = nd_thread_create("logfw-ut-cap", NETDATA_THREAD_OPTION_MANUAL_JOIN, logfw_ut_capture_thread, &cap);

    logfw_ut_wait(&caller.done, 10 * USEC_PER_SEC);
    nd_thread_join(caller_thread);

    // 2. lines are forwarded, the partial line is flushed on delete, the fd is closed
    if(write(c2[PIPE_WRITE], "logfw-ut-line\nlogfw-ut-partial", 30) != 30)
        dprintf(out, "logfw unittest: write failed\n");
    sleep_usec(500 * USEC_PER_MS);
    log_forwarder_del_and_close_token(lf, caller.added);
    sleep_usec(500 * USEC_PER_MS);

    bool ok_stall = logfw_ut_captured(&cap, "logfw-ut-stall");
    bool ok_line = logfw_ut_captured(&cap, "logfw-ut-line");
    bool ok_partial = logfw_ut_captured(&cap, "logfw-ut-partial");
    bool ok_closed = fcntl(c2[PIPE_READ], F_GETFD) == -1 && errno == EBADF;
    dprintf(out, "logfw unittest: stalled line logged: %s, line logged: %s, partial flushed on delete: %s, fd closed: %s\n",
            ok_stall ? "OK" : "FAILED", ok_line ? "OK" : "FAILED", ok_partial ? "OK" : "FAILED", ok_closed ? "OK" : "FAILED");
    errors += !ok_stall + !ok_line + !ok_partial + !ok_closed;

    // 3. stop() flushes the partial line of an entry still registered
    int c3[2];
    if(pipe(c3) == 0) {
        LOGFW_UT_ADD(lf, c3[PIPE_READ], "logfw-ut-3", 4444);
        if(write(c3[PIPE_WRITE], "logfw-ut-tail-on-stop", 21) != 21)
            dprintf(out, "logfw unittest: write failed\n");
        sleep_usec(500 * USEC_PER_MS);
        log_forwarder_stop(lf);
        sleep_usec(200 * USEC_PER_MS);

        bool ok_tail = logfw_ut_captured(&cap, "logfw-ut-tail-on-stop");
        dprintf(out, "logfw unittest: partial flushed on stop: %s\n", ok_tail ? "OK" : "FAILED");
        errors += !ok_tail;
        close(c3[PIPE_WRITE]);
    }
    else {
        log_forwarder_stop(lf);
        errors++;
    }

    __atomic_store_n(&cap.stop, true, __ATOMIC_RELEASE);
    nd_thread_join(cap_thread);

    dup2(out, STDERR_FILENO);
    close(out);
    close(sink[PIPE_READ]);
    close(sink[PIPE_WRITE]);
    close(c1[PIPE_WRITE]);
    close(c2[PIPE_WRITE]);
    buffer_free(cap.wb);

    fprintf(stderr, "logfw unittest: %s (%d errors)\n", errors ? "FAILED" : "OK", errors);
    return errors ? 1 : 0;
}
