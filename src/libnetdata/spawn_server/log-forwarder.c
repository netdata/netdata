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

// Non-blocking pipe I/O. POSIX pipes get O_NONBLOCK. UCRT64 cannot set it on a pipe (its fcntl() handles only
// sockets), so on Windows a read is gated on PeekNamedPipe() and never asks for more than is queued, and the
// notification pipe's write end is switched to PIPE_NOWAIT, so a full pipe returns instead of waiting.
#if defined(OS_WINDOWS)
static bool log_forwarder_set_nonblock(int fd, bool write_end) {
    HANDLE handle = (HANDLE)_get_osfhandle(fd);
    if(handle == INVALID_HANDLE_VALUE || GetFileType(handle) != FILE_TYPE_PIPE)
        return false;

    if(!write_end)
        return true;

    DWORD mode = PIPE_READMODE_BYTE | PIPE_NOWAIT;
    return SetNamedPipeHandleState(handle, &mode, NULL, NULL) != 0;
}

// 0 when the writers are gone (or the fd is not a pipe), -1 with EAGAIN when nothing is queued
static ssize_t log_forwarder_read_nonblock(int fd, void *buf, size_t len) {
    HANDLE handle = (HANDLE)_get_osfhandle(fd);
    DWORD available = 0;
    if(handle == INVALID_HANDLE_VALUE || !PeekNamedPipe(handle, NULL, 0, NULL, &available, NULL))
        return 0;

    if(!available) {
        errno = EAGAIN;
        return -1;
    }

    return read(fd, buf, (unsigned int)MIN(len, (size_t)available));
}

// -1 with EAGAIN when the PIPE_NOWAIT pipe is full
static ssize_t log_forwarder_write_nonblock(int fd, const void *buf, size_t len) {
    HANDLE handle = (HANDLE)_get_osfhandle(fd);
    DWORD written = 0;
    if(handle == INVALID_HANDLE_VALUE || !WriteFile(handle, buf, (DWORD)len, &written, NULL)) {
        errno = EPIPE;
        return -1;
    }

    if(!written) {
        errno = EAGAIN;
        return -1;
    }

    return (ssize_t)written;
}
#else
static inline bool log_forwarder_set_nonblock(int fd, bool write_end __maybe_unused) {
    return sock_setnonblock(fd, true) == 1;
}

static inline ssize_t log_forwarder_read_nonblock(int fd, void *buf, size_t len) {
    return read(fd, buf, len);
}

static inline ssize_t log_forwarder_write_nonblock(int fd, const void *buf, size_t len) {
    return write(fd, buf, len);
}
#endif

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

// Called without the lock. The write end is non-blocking, so a full pipe (or, on Cygwin, contention on the pipe's
// write mutex) returns EAGAIN instead of waiting; the wake-up is then best effort: a full pipe wakes the worker
// anyway, and its 200ms poll timeout picks up the change otherwise. Retries EINTR only.
static void log_forwarder_waker_write_and_exit(LOG_FORWARDER *lf) {
    char ch = 0;
    ssize_t bytes_written;
    do {
        bytes_written = log_forwarder_write_nonblock(lf->pipe_fds[PIPE_WRITE], &ch, 1);
    } while(bytes_written == -1 && errno == EINTR);

    int err = (bytes_written == -1) ? errno : 0;

    spinlock_lock(&lf->spinlock);
    lf->wakers--;
    spinlock_unlock(&lf->spinlock);
    // lf may be freed from here on

    if (bytes_written != 1 && err != EAGAIN && err != EWOULDBLOCK)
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
    bool rd_nonblock = log_forwarder_set_nonblock(lf->pipe_fds[PIPE_READ], false);
    bool wr_nonblock = log_forwarder_set_nonblock(lf->pipe_fds[PIPE_WRITE], true);
    if(!rd_nonblock || !wr_nonblock) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "Log forwarder: Failed to set non-blocking mode on the notification pipe");
        close(lf->pipe_fds[PIPE_READ]);
        close(lf->pipe_fds[PIPE_WRITE]);
        freez(lf);
        return NULL;
    }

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

    // both ends are closed only here, after the last waker: a write never finds the read end closed (SIGPIPE)
    close(lf->pipe_fds[PIPE_READ]);
    close(lf->pipe_fds[PIPE_WRITE]);
    freez(lf);
}

// --------------------------------------------------------------------------------------------------------------------
// managing entries

LOG_FORWARDER_TOKEN log_forwarder_add_fd(LOG_FORWARDER *lf, int fd, const char *cmd, pid_t pid) {
    if(!lf || fd < 0) return LOG_FORWARDER_TOKEN_NONE;

    // the worker must never block on it
    if(!log_forwarder_set_nonblock(fd, false)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "Log forwarder: Failed to set non-blocking mode on fd %d", fd);
        return LOG_FORWARDER_TOKEN_NONE;
    }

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

    // the line is the child's: an errno left by our own reads (EAGAIN on the non-blocking fd) does not belong to it
    errno_clear();
    nd_log(NDLS_COLLECTORS, NDLP_WARNING, "STDERR: %s", msg);
}

// the longest line logged as one record: longer ones are split (the Windows event log takes 16K UTF-16 units)
#define LOG_FORWARDER_MAX_LINE (8 * 1024)

static ssize_t log_forwarder_read_entry(LOG_FORWARDER_ENTRY *entry);

// Worker only, without the lock: log what the child left in the pipe and in the buffer, close the fd, free the entry.
static void log_forwarder_retire_entries(LOG_FORWARDER_ENTRY *gone) {
    while(gone) {
        LOG_FORWARDER_ENTRY *next = gone->next;

        // the fd is non-blocking: read what is queued (a dying child's last lines), bounded
        ssize_t r;
        size_t drained = 0;
        while(drained < 64 * 1024 && (r = log_forwarder_read_entry(gone)) > 0)
            drained += (size_t)r;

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

// Read what is available on one entry, log the complete lines. NUL bytes are dropped, and a line longer than
// LOG_FORWARDER_MAX_LINE is logged in pieces of that size.
// Returns the bytes read, 0 on EOF or a hard error, -1 when nothing is available now (EAGAIN).
static ssize_t log_forwarder_read_entry(LOG_FORWARDER_ENTRY *entry) {
    BUFFER *wb = entry->wb;

    // the buffer never holds more than LOG_FORWARDER_MAX_LINE bytes: a full one is logged below and emptied
    internal_fatal(wb->len >= LOG_FORWARDER_MAX_LINE, "Log forwarder: buffer of %zu bytes was not emptied", buffer_strlen(wb));
    size_t room = LOG_FORWARDER_MAX_LINE - wb->len;
    buffer_need_bytes(wb, room + 1); // + 1: buffer_tostring() of a full buffer must not grow it

    ssize_t ret;
    do {
        ret = log_forwarder_read_nonblock(entry->fd, &wb->buffer[wb->len], room);
    } while(ret == -1 && errno == EINTR);

    if(ret > 0) {
        // drop NUL bytes (binary output, UTF-16 text): the string functions below would stop at them,
        // never find the newline behind them and let the buffer grow until the child exits.
        // ret stays the bytes read, so a read of only NULs is not taken for EOF.
        char *s = &wb->buffer[wb->len], *e = s + ret;
        char *d = memchr(s, '\0', (size_t)ret);
        if(d) {
            for(s = d; s < e; s++)
                if(*s) *d++ = *s;
        }
        else
            d = e;

        wb->len += (size_t)(d - &wb->buffer[wb->len]);
    }
    else if(ret == 0 || (errno != EAGAIN && errno != EWOULDBLOCK))
        // EOF or error
        ret = 0;
    else
        ret = -1;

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

    // a line that fills the buffer is logged in pieces of LOG_FORWARDER_MAX_LINE bytes
    if(wb->len >= LOG_FORWARDER_MAX_LINE) {
        log_forwarder_log(entry, buffer_tostring(wb));
        buffer_flush(wb);
    }

    return ret;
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
        int ret;

#ifdef OS_WINDOWS
        // On Windows, WSAPoll() (which poll() maps to) only accepts sockets — pipe handles
        // return WSAENOTSOCK (10038). Use WaitForMultipleObjects with the underlying HANDLEs.
        {
            size_t i;
            for(i = 0; i < nfds; i++)
                pfds[i].revents = 0;

            if(nfds <= MAXIMUM_WAIT_OBJECTS) {
                HANDLE handles[MAXIMUM_WAIT_OBJECTS];
                bool ok = true;
                for(i = 0; i < nfds && ok; i++) {
                    handles[i] = (HANDLE)_get_osfhandle(pfds[i].fd);
                    if(handles[i] == INVALID_HANDLE_VALUE) ok = false;
                }

                if(ok) {
                    DWORD wr = WaitForMultipleObjects((DWORD)nfds, handles, FALSE, (DWORD)timeout);
                    // Anonymous pipe handles do not reliably signal readability
                    // through WaitForMultipleObjects. Always probe every pipe,
                    // including WAIT_FAILED/WAIT_ABANDONED, so queued stderr is
                    // drained even when the wait result is unusable.
                    ret = 0;
                    for(i = 0; i < nfds; i++) {
                        DWORD avail = 0;
                        if(!PeekNamedPipe(handles[i], NULL, 0, NULL, &avail, NULL))
                            pfds[i].revents = POLLHUP;
                        else if(avail > 0)
                            pfds[i].revents = POLLIN;
                        if(pfds[i].revents) ret++;
                    }

                    if((wr == WAIT_FAILED || wr == WAIT_ABANDONED_0) && ret == 0) {
                        Sleep((DWORD)timeout);
                    }
                    else if(ret == 0 && wr != WAIT_TIMEOUT) {
                        // A signalled anonymous pipe can still have no bytes
                        // available to PeekNamedPipe(); avoid a tight retry loop.
                        Sleep(10);
                    }
                }
                else {
                    ret = poll(pfds, (nfds_t)nfds, timeout); // invalid handle — fall through
                }
            }
            else {
                // WaitForMultipleObjects is limited to MAXIMUM_WAIT_OBJECTS;
                // anonymous pipes are not sockets, so WSAPoll cannot be used
                // as a fallback for larger sets. Probe each pipe directly.
                ret = 0;
                for(i = 0; i < nfds; i++) {
                    HANDLE handle = (HANDLE)_get_osfhandle(pfds[i].fd);
                    DWORD avail = 0;
                    if(handle == INVALID_HANDLE_VALUE || !PeekNamedPipe(handle, NULL, 0, NULL, &avail, NULL))
                        pfds[i].revents = POLLHUP;
                    else if(avail > 0)
                        pfds[i].revents = POLLIN;
                    if(pfds[i].revents) ret++;
                }
                if(ret == 0)
                    Sleep((DWORD)timeout);
            }
        }
#else
        ret = poll(pfds, (nfds_t)nfds, timeout);
#endif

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
                while((bytes_read = log_forwarder_read_nonblock(lf->pipe_fds[PIPE_READ], buf, sizeof(buf))) > 0)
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
                    alive = log_forwarder_read_entry(entry) != 0;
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
}

// --------------------------------------------------------------------------------------------------------------------
// unittest

#if defined(OS_WINDOWS)
// The test stalls stderr through a full non-blocking pipe and watches pipes with ioctl(FIONREAD) and
// fcntl(F_GETFD); UCRT64 offers none of these on pipes.
int log_forwarder_unittest(void) {
    fprintf(stderr, "logfw unittest: skipped on Windows\n");
    return 0;
}
#else

// Collector logs go to stderr before nd_log is initialized (the -W path), so the test points fd 2 at a pipe it
// controls: full to stall the log sink, drained to capture what the forwarder logged.

#define LOGFW_UT_ADD(lf, fd, cmd, pid) log_forwarder_add_fd(lf, fd, cmd, pid)

struct logfw_ut_capture {
    int fd;                     // read end of the pipe now at fd 2
    bool go;                    // start draining
    bool stop;
    bool eof;                   // every writer of the pipe is closed: all output captured
    SPINLOCK spinlock;
    BUFFER *wb;
};

static void logfw_ut_capture_thread(void *arg) {
    struct logfw_ut_capture *c = arg;
    char buf[4096];

    while(!__atomic_load_n(&c->go, __ATOMIC_ACQUIRE) && !__atomic_load_n(&c->stop, __ATOMIC_ACQUIRE))
        sleep_usec(5 * USEC_PER_MS);

    while(!__atomic_load_n(&c->stop, __ATOMIC_ACQUIRE)) {
        ssize_t n = read(c->fd, buf, sizeof(buf));
        if(n > 0) {
            spinlock_lock(&c->spinlock);
            buffer_fast_strcat(c->wb, buf, n);
            spinlock_unlock(&c->spinlock);
        }
        else if(n == 0) {
            __atomic_store_n(&c->eof, true, __ATOMIC_RELEASE);
            break;
        }
        else
            sleep_usec(5 * USEC_PER_MS);
    }
}

static size_t logfw_ut_count(struct logfw_ut_capture *c, const char *needle) {
    size_t n = 0;
    spinlock_lock(&c->spinlock);
    for(const char *s = strstr(buffer_tostring(c->wb), needle); s ; s = strstr(s + 1, needle))
        n++;
    spinlock_unlock(&c->spinlock);
    return n;
}

struct logfw_ut_caller {
    LOG_FORWARDER *lf;
    LOG_FORWARDER_TOKEN del_token;
    int add_fd;
    LOG_FORWARDER_TOKEN added;
    bool go;                    // start calling
    bool done;
};

static void logfw_ut_caller_thread(void *arg) {
    struct logfw_ut_caller *c = arg;
    while(!__atomic_load_n(&c->go, __ATOMIC_ACQUIRE))
        sleep_usec(1 * USEC_PER_MS);

    c->added = LOGFW_UT_ADD(c->lf, c->add_fd, "logfw-ut-2", 4343);
    log_forwarder_del_and_close_token(c->lf, c->del_token);
    __atomic_store_n(&c->done, true, __ATOMIC_RELEASE);
}

struct logfw_ut_stopper {
    LOG_FORWARDER *lf;
    bool done;
};

// stop() joins the worker: run it here, so that a worker that never finishes fails the test instead of hanging it
static void logfw_ut_stopper_thread(void *arg) {
    struct logfw_ut_stopper *s = arg;
    log_forwarder_stop(s->lf);
    __atomic_store_n(&s->done, true, __ATOMIC_RELEASE);
}

static bool logfw_ut_wait(bool *flag, usec_t timeout_ut) {
    usec_t until = now_monotonic_usec() + timeout_ut;
    while(!__atomic_load_n(flag, __ATOMIC_ACQUIRE) && now_monotonic_usec() < until)
        sleep_usec(10 * USEC_PER_MS);
    return __atomic_load_n(flag, __ATOMIC_ACQUIRE);
}

// wait until the worker has read everything written to fd (so it is past poll() and into logging)
static bool logfw_ut_wait_consumed(int fd, usec_t timeout_ut) {
    usec_t until = now_monotonic_usec() + timeout_ut;
    int pending = 1;
    while(ioctl(fd, FIONREAD, &pending) == 0 && pending > 0 && now_monotonic_usec() < until)
        sleep_usec(10 * USEC_PER_MS);
    return pending == 0;
}

// wait until fd is closed (by the forwarder)
static bool logfw_ut_wait_closed(int fd, usec_t timeout_ut) {
    usec_t until = now_monotonic_usec() + timeout_ut;
    while(fcntl(fd, F_GETFD) != -1 && now_monotonic_usec() < until)
        sleep_usec(10 * USEC_PER_MS);
    return fcntl(fd, F_GETFD) == -1 && errno == EBADF;
}

// runs of at least 100 `ch` in the capture: their total length and the longest one
static void logfw_ut_runs(struct logfw_ut_capture *c, char ch, size_t *total, size_t *longest) {
    *total = *longest = 0;
    spinlock_lock(&c->spinlock);
    for(const char *s = buffer_tostring(c->wb); *s ; ) {
        size_t n = 0;
        while(s[n] == ch) n++;
        if(n >= 100) {
            *total += n;
            if(n > *longest) *longest = n;
        }
        s += n ? n : 1;
    }
    spinlock_unlock(&c->spinlock);
}

// write all of it while the forwarder drains the pipe; a forwarder that stops draining fails the write, not hangs it
static bool logfw_ut_write(int out, int fd, const void *data, size_t len) {
    if(sock_setnonblock(fd, true) != 1) {
        dprintf(out, "logfw unittest: cannot set non-blocking mode\n");
        return false;
    }

    const char *p = data;
    usec_t until = now_monotonic_usec() + 5 * USEC_PER_SEC;
    while(len) {
        ssize_t n = write(fd, p, len);
        if(n > 0) {
            p += n;
            len -= (size_t)n;
        }
        else if(n == -1 && (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK) && now_monotonic_usec() < until)
            sleep_usec(1 * USEC_PER_MS);
        else {
            dprintf(out, "logfw unittest: write failed\n");
            return false;
        }
    }
    return true;
}

static void logfw_ut_check(int out, int *errors, const char *what, bool ok) {
    dprintf(out, "logfw unittest: %s: %s\n", what, ok ? "OK" : "FAILED");
    if(!ok) (*errors)++;
}

// A failed setup or a caller that never returns ends the test process here: its threads may still be using the
// test's stack and fds, or be blocked on the stalled sink.
static NORETURN void logfw_ut_abort(int out, const char *why) {
    dprintf(out, "logfw unittest: %s\nlogfw unittest: FAILED\n", why);
    _exit(1);
}

int log_forwarder_unittest(void) {
    int errors = 0;
    int out = dup(STDERR_FILENO);      // the test reports here
    if(out == -1)
        return 1;

    int sink[2], c1[2], c2[2], c3[2], c4[2], c5[2];
    if(pipe(sink) == -1 || pipe(c1) == -1 || pipe(c2) == -1 || pipe(c3) == -1 || pipe(c4) == -1 || pipe(c5) == -1)
        logfw_ut_abort(out, "cannot create pipes");

    if(sock_setnonblock(sink[PIPE_WRITE], true) != 1 || sock_setnonblock(sink[PIPE_READ], true) != 1)
        logfw_ut_abort(out, "cannot set non-blocking mode");

    // Everything that can fail or log is set up before stderr is stalled: a line logged then would block the test.
    // The threads wait for their `go`.
    struct logfw_ut_capture cap = { .fd = sink[PIPE_READ], .wb = buffer_create(0, NULL) };
    spinlock_init(&cap.spinlock);
    ND_THREAD *cap_thread = nd_thread_create("logfw-ut-cap", NETDATA_THREAD_OPTION_MANUAL_JOIN, logfw_ut_capture_thread, &cap);

    LOG_FORWARDER *lf = log_forwarder_start();
    LOG_FORWARDER_TOKEN t1 = LOGFW_UT_ADD(lf, c1[PIPE_READ], "logfw-ut-1", 4242);

    struct logfw_ut_caller caller = { .lf = lf, .del_token = t1, .add_fd = c2[PIPE_READ] };
    ND_THREAD *caller_thread = nd_thread_create("logfw-ut-call", NETDATA_THREAD_OPTION_MANUAL_JOIN, logfw_ut_caller_thread, &caller);

    if(!cap_thread || !lf || t1 == LOG_FORWARDER_TOKEN_NONE || !caller_thread)
        logfw_ut_abort(out, "cannot start the threads or the forwarder");

    // fill the sink pipe, then make it the (blocking) stderr: without both the worker would not stall
    char junk[4096];
    memset(junk, 'x', sizeof(junk));
    while(write(sink[PIPE_WRITE], junk, sizeof(junk)) > 0) ;
    while(write(sink[PIPE_WRITE], junk, 1) > 0) ;
    if(sock_setnonblock(sink[PIPE_WRITE], false) != 0 || dup2(sink[PIPE_WRITE], STDERR_FILENO) == -1)
        logfw_ut_abort(out, "cannot set up the stalled log sink");

    // 1. a stalled log sink must not stall the callers

    // the worker reads this line and blocks writing it to the full sink
    if(write(c1[PIPE_WRITE], "logfw-ut-stall\n", 15) != 15)
        dprintf(out, "logfw unittest: write failed\n");
    bool consumed = logfw_ut_wait_consumed(c1[PIPE_READ], 2 * USEC_PER_SEC);
    logfw_ut_check(out, &errors, "worker read the line that stalls it", consumed);
    sleep_usec(200 * USEC_PER_MS);

    // queued while the worker is stalled, deleted before it gets to read it: must still be logged
    if(write(c1[PIPE_WRITE], "logfw-ut-last-words\n", 20) != 20)
        dprintf(out, "logfw unittest: write failed\n");

    __atomic_store_n(&caller.go, true, __ATOMIC_RELEASE);
    logfw_ut_check(out, &errors, "add + del return while the log sink is stalled",
                   logfw_ut_wait(&caller.done, 3 * USEC_PER_SEC));

    // release the sink and capture everything from now on
    __atomic_store_n(&cap.go, true, __ATOMIC_RELEASE);

    if(!logfw_ut_wait(&caller.done, 10 * USEC_PER_SEC))
        logfw_ut_abort(out, "add + del still blocked after the log sink was released");
    nd_thread_join(caller_thread);
    logfw_ut_check(out, &errors, "stalled entry's fd closed after delete",
                   logfw_ut_wait_closed(c1[PIPE_READ], 5 * USEC_PER_SEC));

    // 2. lines are forwarded once, the partial line is flushed on delete, the fd is closed
    if(write(c2[PIPE_WRITE], "logfw-ut-line\nlogfw-ut-partial", 30) != 30)
        dprintf(out, "logfw unittest: write failed\n");
    logfw_ut_wait_consumed(c2[PIPE_READ], 2 * USEC_PER_SEC);
    log_forwarder_del_and_close_token(lf, caller.added);

    logfw_ut_check(out, &errors, "fd closed after delete", logfw_ut_wait_closed(c2[PIPE_READ], 5 * USEC_PER_SEC));

    // 3. NUL bytes are dropped: they neither hide the newline behind them nor end the entry
    LOG_FORWARDER_TOKEN t4 = LOGFW_UT_ADD(lf, c4[PIPE_READ], "logfw-ut-4", 4545);
    if(t4 == LOG_FORWARDER_TOKEN_NONE)
        logfw_ut_abort(out, "cannot add the NUL test entry");
    static const char nul_line[] = "logfw-ut-nul-a\0b\n";
    logfw_ut_check(out, &errors, "line with a NUL byte read",
                   logfw_ut_write(out, c4[PIPE_WRITE], nul_line, sizeof(nul_line) - 1) &&
                   logfw_ut_wait_consumed(c4[PIPE_READ], 2 * USEC_PER_SEC));

    // a read of only NULs is not EOF: the entry must survive a few worker loops (a false EOF retires it in one)
    static const char zeros[16] = { 0 };
    logfw_ut_check(out, &errors, "read of only NULs read",
                   logfw_ut_write(out, c4[PIPE_WRITE], zeros, sizeof(zeros)) &&
                   logfw_ut_wait_consumed(c4[PIPE_READ], 2 * USEC_PER_SEC));
    sleep_usec(1 * USEC_PER_SEC);
    bool zeros_alive = fcntl(c4[PIPE_READ], F_GETFD) != -1;
    logfw_ut_check(out, &errors, "entry alive after a read of only NULs", zeros_alive);
    if(zeros_alive && logfw_ut_write(out, c4[PIPE_WRITE], "logfw-ut-after-zeros\n", 21))
        logfw_ut_wait_consumed(c4[PIPE_READ], 2 * USEC_PER_SEC);
    log_forwarder_del_and_close_token(lf, t4);
    logfw_ut_wait_closed(c4[PIPE_READ], 5 * USEC_PER_SEC);

    // 4. a line without a newline is logged in bounded pieces as it arrives, not only when the entry goes
    LOG_FORWARDER_TOKEN t5 = LOGFW_UT_ADD(lf, c5[PIPE_READ], "logfw-ut-5", 4646);
    if(t5 == LOG_FORWARDER_TOKEN_NONE)
        logfw_ut_abort(out, "cannot add the long line test entry");
    char long_line[20000];
    memset(long_line, 'Z', sizeof(long_line));
    logfw_ut_check(out, &errors, "long line read",
                   logfw_ut_write(out, c5[PIPE_WRITE], long_line, sizeof(long_line)) &&
                   logfw_ut_wait_consumed(c5[PIPE_READ], 2 * USEC_PER_SEC));

    size_t z_total, z_longest;
    usec_t z_until = now_monotonic_usec() + 5 * USEC_PER_SEC;
    do {
        logfw_ut_runs(&cap, 'Z', &z_total, &z_longest);
        if(z_total >= 2 * LOG_FORWARDER_MAX_LINE) break;
        sleep_usec(10 * USEC_PER_MS);
    } while(now_monotonic_usec() < z_until);
    logfw_ut_check(out, &errors, "long line logged in pieces before the entry is deleted",
                   z_total == 2 * LOG_FORWARDER_MAX_LINE && z_longest <= LOG_FORWARDER_MAX_LINE);

    log_forwarder_del_and_close_token(lf, t5);
    logfw_ut_wait_closed(c5[PIPE_READ], 5 * USEC_PER_SEC);

    // 5. stop() flushes the partial line of an entry still registered
    LOGFW_UT_ADD(lf, c3[PIPE_READ], "logfw-ut-3", 4444);
    if(write(c3[PIPE_WRITE], "logfw-ut-tail-on-stop", 21) != 21)
        dprintf(out, "logfw unittest: write failed\n");
    logfw_ut_wait_consumed(c3[PIPE_READ], 2 * USEC_PER_SEC);
    struct logfw_ut_stopper stopper = { .lf = lf };
    ND_THREAD *stop_thread = nd_thread_create("logfw-ut-stop", NETDATA_THREAD_OPTION_MANUAL_JOIN, logfw_ut_stopper_thread, &stopper);
    if(!stop_thread)
        logfw_ut_abort(out, "cannot start the stop thread");
    if(!logfw_ut_wait(&stopper.done, 10 * USEC_PER_SEC))
        logfw_ut_abort(out, "log_forwarder_stop() did not return");
    nd_thread_join(stop_thread);

    // the forwarder is gone: close every writer of the sink and capture up to EOF, so that nothing logged is missed
    if(dup2(out, STDERR_FILENO) == -1)
        logfw_ut_abort(out, "cannot restore stderr");
    close(sink[PIPE_WRITE]);
    if(!logfw_ut_wait(&cap.eof, 5 * USEC_PER_SEC))
        logfw_ut_abort(out, "the log sink did not reach EOF");
    nd_thread_join(cap_thread);

    logfw_ut_check(out, &errors, "stalled line logged once", logfw_ut_count(&cap, "logfw-ut-stall") == 1);
    logfw_ut_check(out, &errors, "queued line drained on delete", logfw_ut_count(&cap, "logfw-ut-last-words") == 1);
    logfw_ut_check(out, &errors, "line logged once", logfw_ut_count(&cap, "logfw-ut-line") == 1);
    logfw_ut_check(out, &errors, "partial line flushed on delete", logfw_ut_count(&cap, "logfw-ut-partial") == 1);
    logfw_ut_check(out, &errors, "partial line flushed on stop", logfw_ut_count(&cap, "logfw-ut-tail-on-stop") == 1);
    logfw_ut_check(out, &errors, "NUL byte dropped, its line logged", logfw_ut_count(&cap, "logfw-ut-nul-ab") == 1);
    logfw_ut_check(out, &errors, "line after a read of only NULs logged", logfw_ut_count(&cap, "logfw-ut-after-zeros") == 1);

    logfw_ut_runs(&cap, 'Z', &z_total, &z_longest);
    logfw_ut_check(out, &errors, "long line logged whole", z_total == sizeof(long_line));
    logfw_ut_check(out, &errors, "long line split into bounded pieces", z_longest <= LOG_FORWARDER_MAX_LINE);

    close(out);
    // the read ends of c1..c5 were adopted and closed by the forwarder
    close(sink[PIPE_READ]);
    close(c1[PIPE_WRITE]);
    close(c2[PIPE_WRITE]);
    close(c3[PIPE_WRITE]);
    close(c4[PIPE_WRITE]);
    close(c5[PIPE_WRITE]);
    buffer_free(cap.wb);

    fprintf(stderr, "logfw unittest: %s (%d errors)\n", errors ? "FAILED" : "OK", errors);
    return errors ? 1 : 0;
}
#endif // OS_WINDOWS
