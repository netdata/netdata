// SPDX-License-Identifier: GPL-3.0-or-later

#include "libnetdata/libnetdata.h"

// Deterministic unit tests for the baseline rw-spinlock API semantics that
// already hold on master. These tests intentionally avoid timing/sleep-based
// concurrency assertions (kept in the rwlockstest benchmark) so they stay
// reproducible. They also intentionally do NOT assert writer-priority,
// writer-starvation prevention, or writer-pending reader blocking; those
// behaviors belong with the PR that introduces them.

#define RW_TEST(condition, msg) do {                                            \
        if (!(condition)) {                                                     \
            fprintf(stderr, "rw-spinlock unittest FAILED: %s (%s:%d)\n",        \
                    (msg), __FUNCTION__, __LINE__);                             \
            errors++;                                                           \
        }                                                                       \
    } while(0)

// ----------------------------------------------------------------------------
// reader registry helpers: a thread that takes a read lock and holds it until told to release it

struct rw_test_reader {
    RW_SPINLOCK *lock;
    const char *name;
    bool unlock_before_exit;
    uint32_t tid;       // set by the reader
    int ready;          // the reader holds the lock
    int release;        // the reader may release it and exit
};

static void *rw_test_reader_thread(void *ptr) {
    struct rw_test_reader *r = ptr;
    uv_thread_set_name_np(r->name);
    __atomic_store_n(&r->tid, (uint32_t)gettid_cached(), __ATOMIC_RELAXED);

    rw_spinlock_read_lock(r->lock);
    __atomic_store_n(&r->ready, 1, __ATOMIC_RELEASE);

    while(!__atomic_load_n(&r->release, __ATOMIC_ACQUIRE))
        sleep_usec(1000);

    if(r->unlock_before_exit)
        rw_spinlock_read_unlock(r->lock);

    return NULL;
}

static bool rw_test_reader_start(pthread_t *thread, struct rw_test_reader *r) {
    if(pthread_create(thread, NULL, rw_test_reader_thread, r) != 0)
        return false;

    while(!__atomic_load_n(&r->ready, __ATOMIC_ACQUIRE))
        sleep_usec(1000);

    return true;
}

static void rw_test_reader_stop(pthread_t thread, struct rw_test_reader *r) {
    __atomic_store_n(&r->release, 1, __ATOMIC_RELEASE);
    pthread_join(thread, NULL);
}

static size_t rw_test_readers(RW_SPINLOCK *lock, bool *self_holds) {
    uint32_t tids[8];
    return rw_spinlock_readers_sample(lock, tids, _countof(tids), self_holds);
}

static int rw_spinlock_reader_registry_unittest(void) {
    int errors = 0;
    char buf[RW_SPINLOCK_DEADLOCK_MESSAGE_MAX], needle[64];
    uint32_t self = (uint32_t)gettid_cached();
    bool self_holds;

    // ----------------------------------------------------------------------
    // a reader in another thread is named; once it releases, it is gone
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        struct rw_test_reader r = { .lock = &lock, .name = "rwtest[rd]", .unlock_before_exit = true };
        pthread_t th;
        bool started = rw_test_reader_start(&th, &r);
        RW_TEST(started, "reader thread started");
        if(started) {
            uint32_t tids[2] = { 0 };
            size_t found = rw_spinlock_readers_sample(&lock, tids, _countof(tids), &self_holds);
            RW_TEST(found == 1 && tids[0] == r.tid && !self_holds, "other thread's read hold is recorded");

            rw_spinlock_deadlock_holder_details(buf, sizeof(buf), &lock, self, 0);
            snprintfz(needle, sizeof(needle), " [readers: tid=%u", r.tid);
            RW_TEST(strncmp(buf, needle, strlen(needle)) == 0 && buf[strlen(buf) - 1] == ']', "details name the reader");
#if defined(OS_LINUX)
            RW_TEST(strstr(buf, "'rwtest[rd]'") != NULL, "details carry the reader's thread name");
#endif

            // the writer form describes another thread too
            rw_spinlock_deadlock_holder_details(buf, sizeof(buf), &lock, self, r.tid);
            snprintfz(needle, sizeof(needle), " [writer tid=%u", r.tid);
            RW_TEST(strncmp(buf, needle, strlen(needle)) == 0, "details describe the writer");
#if defined(OS_LINUX)
            RW_TEST(strstr(buf, "'rwtest[rd]'") != NULL, "writer details carry the thread name");
#endif

            // a writer that is this thread adds nothing (the holder text already says "this thread")
            rw_spinlock_deadlock_holder_details(buf, sizeof(buf), &lock, self, self);
            RW_TEST(buf[0] == '\0', "no details for a self-held write lock");

            rw_test_reader_stop(th, &r);
            RW_TEST(rw_test_readers(&lock, &self_holds) == 0 && !self_holds, "released read hold is gone");

            rw_spinlock_deadlock_holder_details(buf, sizeof(buf), &lock, self, 0);
            RW_TEST(strcmp(buf, " [readers: none recorded]") == 0, "details say when no reader is recorded");
            RW_TEST(lock.counter == 0, "lock free after the reader test");
        }
    }

    // ----------------------------------------------------------------------
    // this thread: tryread is recorded, a failed tryread is not, the self marker
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        RW_TEST(rw_spinlock_tryread_lock(&lock), "tryread succeeds");
        RW_TEST(rw_test_readers(&lock, &self_holds) == 0 && self_holds, "tryread hold is recorded");

        rw_spinlock_deadlock_holder_details(buf, sizeof(buf), &lock, self, 0);
        snprintfz(needle, sizeof(needle), " [readers: tid=%u (this thread)]", self);
        RW_TEST(strcmp(buf, needle) == 0, "self marker for an upgrade self-deadlock");

        rw_spinlock_read_unlock(&lock);
        RW_TEST(rw_test_readers(&lock, &self_holds) == 0 && !self_holds, "tryread hold released");

        rw_spinlock_write_lock(&lock);
        RW_TEST(!rw_spinlock_tryread_lock(&lock), "tryread fails under a writer");
        RW_TEST(rw_test_readers(&lock, &self_holds) == 0 && !self_holds, "failed tryread is not recorded");
        rw_spinlock_write_unlock(&lock);
    }

    // ----------------------------------------------------------------------
    // recursion and out-of-order release
    {
        RW_SPINLOCK a = RW_SPINLOCK_INITIALIZER, b = RW_SPINLOCK_INITIALIZER;
        rw_spinlock_read_lock(&a);
        rw_spinlock_read_lock(&b);
        rw_spinlock_read_lock(&a);

        rw_spinlock_read_unlock(&a);
        rw_test_readers(&a, &self_holds);
        RW_TEST(self_holds, "recursive hold survives one release");

        rw_spinlock_read_unlock(&b);
        rw_test_readers(&b, &self_holds);
        RW_TEST(!self_holds, "out-of-order release clears its own lock");
        rw_test_readers(&a, &self_holds);
        RW_TEST(self_holds, "out-of-order release leaves the other lock");

        rw_spinlock_read_unlock(&a);
        rw_test_readers(&a, &self_holds);
        RW_TEST(!self_holds, "last recursive release clears the lock");
    }

    // ----------------------------------------------------------------------
    // more read locks than stack entries (8): the extra one is not recorded, the others still are, released in
    // acquisition order (all out of order) nothing is left behind
    {
        RW_SPINLOCK l[9];
        for(size_t i = 0; i < 9; i++) {
            rw_spinlock_init(&l[i]);
            rw_spinlock_read_lock(&l[i]);
        }

        for(size_t i = 0; i < 8; i++) {
            rw_test_readers(&l[i], &self_holds);
            RW_TEST(self_holds, "first eight locks recorded");
        }
        rw_test_readers(&l[8], &self_holds);
        RW_TEST(!self_holds, "ninth lock not recorded");

        for(size_t i = 0; i < 9; i++) {
            rw_spinlock_read_unlock(&l[i]);
            for(size_t k = 0; k < 9; k++) {
                rw_test_readers(&l[k], &self_holds);
                RW_TEST(self_holds == (k > i && k < 8), "out-of-order release keeps exactly the held locks");
            }
        }

        for(size_t i = 0; i < 9; i++)
            RW_TEST(l[i].counter == 0, "overflow leaves the locks free");

        // a lock taken while the stack was full, also held below in the stack: releases never over-report
        RW_SPINLOCK x = RW_SPINLOCK_INITIALIZER;
        rw_spinlock_read_lock(&x);
        for(size_t i = 0; i < 7; i++)
            rw_spinlock_read_lock(&l[i]);
        rw_spinlock_read_lock(&x);              // not recorded: the stack is full
        rw_spinlock_read_unlock(&x);            // removes the recorded entry of x
        rw_test_readers(&x, &self_holds);
        RW_TEST(!self_holds, "a hold taken on a full stack is missed, not misattributed");
        rw_spinlock_read_unlock(&x);
        for(size_t i = 7; i > 0; i--)
            rw_spinlock_read_unlock(&l[i - 1]);
        rw_test_readers(&x, &self_holds);
        RW_TEST(!self_holds && x.counter == 0, "stack empty after the full-stack test");

        rw_spinlock_read_lock(&l[8]);
        rw_test_readers(&l[8], &self_holds);
        RW_TEST(self_holds, "entries are reused after release");
        rw_spinlock_read_unlock(&l[8]);
    }

    // ----------------------------------------------------------------------
    // a thread that exits holding a read lock retires its record (the lock itself stays read-locked)
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        struct rw_test_reader r = { .lock = &lock, .name = "rwtest-exit", .unlock_before_exit = false };
        pthread_t th;
        bool started = rw_test_reader_start(&th, &r);
        RW_TEST(started, "exiting reader started");
        if(started) {
            RW_TEST(rw_test_readers(&lock, &self_holds) == 1, "exiting reader recorded");
            rw_test_reader_stop(th, &r);
            RW_TEST(rw_test_readers(&lock, &self_holds) == 0, "thread exit retires the record");
            RW_TEST(lock.counter == 1, "the real reader count is left alone");
            rw_spinlock_read_unlock(&lock);
            RW_TEST(lock.counter == 0, "lock released by hand");
        }
    }

#if !defined(OS_WINDOWS)
    // ----------------------------------------------------------------------
    // fork: the child keeps only its own (forking) thread's record, the parent keeps all of them
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        struct rw_test_reader r = { .lock = &lock, .name = "rwtest-fork", .unlock_before_exit = true };
        pthread_t th;
        bool started = rw_test_reader_start(&th, &r);
        RW_TEST(started, "fork reader started");
        if(started) {
            rw_spinlock_read_lock(&lock);

            pid_t pid = fork();
            if(pid == 0) {
                bool child_self;
                size_t others = rw_test_readers(&lock, &child_self);
                uint32_t child_tid = (uint32_t)gettid_cached();
                char child_buf[RW_SPINLOCK_DEADLOCK_MESSAGE_MAX], child_needle[64];
                rw_spinlock_deadlock_holder_details(child_buf, sizeof(child_buf), &lock, child_tid, 0);
                snprintfz(child_needle, sizeof(child_needle), " [readers: tid=%u (this thread)]", child_tid);
                _exit((others == 0 && child_self && child_tid == (uint32_t)os_gettid() &&
                       strcmp(child_buf, child_needle) == 0) ? 0 : 1);
        }

        int status = -1;
        RW_TEST(pid > 0 && waitpid(pid, &status, 0) == pid && WIFEXITED(status) && WEXITSTATUS(status) == 0,
                "fork child keeps only its own record, under its own tid");

        RW_TEST(rw_test_readers(&lock, &self_holds) == 1 && self_holds, "parent records intact after fork");

        rw_spinlock_read_unlock(&lock);
        rw_test_reader_stop(th, &r);
        RW_TEST(lock.counter == 0, "lock free after the fork test");
        }
    }
#endif

    // ----------------------------------------------------------------------
    // the whole fatal message stays within the persisted 511 characters, ending in a complete entry
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        struct rw_test_reader r[3] = {
            { .lock = &lock, .name = "rwtest-long-name-1", .unlock_before_exit = true },
            { .lock = &lock, .name = "rwtest-long-name-2", .unlock_before_exit = true },
            { .lock = &lock, .name = "rwtest-long-name-3", .unlock_before_exit = true },
        };
        pthread_t th[3];
        bool started[3], all_started = true;
        for(size_t i = 0; i < 3; i++) {
            started[i] = rw_test_reader_start(&th[i], &r[i]);
            RW_TEST(started[i], "long-name reader started");
            all_started = all_started && started[i];
        }
        rw_spinlock_read_lock(&lock);

        char holder[256];
        rw_spinlock_deadlock_holder_format(holder, sizeof(holder), self, 0, 4294967295U,
                                           4294967295U, 4294967295U, 4294967295U);
        int prefix = snprintfz(buf, sizeof(buf), "DEADLOCK DETECTED: %s in function '%s' could not be acquired for %"PRIi64" seconds %s",
                               "rw-spinlock write lock", "dictionary_index_lock_rdlock_with_a_long_name",
                               (int64_t)9223372036854775807LL, holder);
        RW_TEST(prefix > 0 && (size_t)prefix < sizeof(buf) - 1, "prefix fits");
        rw_spinlock_deadlock_holder_details(&buf[prefix], sizeof(buf) - (size_t)prefix, &lock, self, 0);

        size_t len = strlen(buf);
        RW_TEST(len <= 511 && buf[len - 1] == ']', "worst-case fatal message fits and ends complete");
        if(all_started)
            RW_TEST(strstr(buf, "(this thread)") != NULL && strstr(buf, "more]") != NULL, "worst case lists self and counts the rest");

        // room for the header, self and the 12-byte closing reserve, not one byte more for a reader entry:
        // the readers are counted, not cut
        char small[64];
        char self_entry[32];
        snprintfz(self_entry, sizeof(self_entry), " tid=%u (this thread)", self);
        size_t small_size = strlen(" [readers:") + strlen(self_entry) + 12 + 1;
        RW_TEST(small_size <= sizeof(small), "short destination size fits the test buffer");
        rw_spinlock_deadlock_holder_details(small, MIN(small_size, sizeof(small)), &lock, self, 0);
        len = strlen(small);
        RW_TEST(len < small_size && strstr(small, "(this thread)") != NULL && strchr(small, ',') == NULL,
                "short destination keeps self and drops the reader entries");
        if(all_started)
            RW_TEST(len >= 9 && strcmp(&small[len - 9], " +3 more]") == 0, "short destination counts every reader");

        // no room for the block at all: nothing is written
        char tiny[16];
        rw_spinlock_deadlock_holder_details(tiny, sizeof(tiny), &lock, self, 0);
        RW_TEST(tiny[0] == '\0', "destination too short for the block stays empty");

        rw_spinlock_read_unlock(&lock);
        for(size_t i = 0; i < 3; i++)
            if(started[i])
                rw_test_reader_stop(th[i], &r[i]);
        RW_TEST(lock.counter == 0, "lock free after the length test");
    }

    return errors;
}

int rw_spinlock_unittest(void) {
    int errors = 0;

    fprintf(stderr, "\nrunning rw-spinlock unittest\n");

    // ----------------------------------------------------------------------
    // initialization: a freshly initialized lock has no writer and no readers,
    // and a static initializer produces the same state.
    {
        RW_SPINLOCK lock;
        rw_spinlock_init(&lock);
        RW_TEST(lock.writer == 0, "init clears writer");
        RW_TEST(lock.counter == 0, "init clears counter");

        RW_SPINLOCK lock_static = RW_SPINLOCK_INITIALIZER;
        RW_TEST(lock_static.writer == 0, "static initializer clears writer");
        RW_TEST(lock_static.counter == 0, "static initializer clears counter");
    }

    // ----------------------------------------------------------------------
    // tryread on a free lock succeeds, and read_unlock restores the free state.
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        RW_TEST(rw_spinlock_tryread_lock(&lock) == true, "tryread succeeds on free lock");
        rw_spinlock_read_unlock(&lock);
        RW_TEST(lock.counter == 0, "read_unlock restores free state");
    }

    // ----------------------------------------------------------------------
    // concurrent (and recursive) readers: a shared lock admits multiple
    // simultaneous read holders. With no writer held or pending, the same
    // thread can take the read lock repeatedly; each acquisition succeeds and
    // each unlock is balanced.
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        const int readers = 5;

        for (int i = 0; i < readers; i++)
            RW_TEST(rw_spinlock_tryread_lock(&lock) == true, "additional reader admitted");

        // a writer must not be able to enter while readers are present
        RW_TEST(rw_spinlock_trywrite_lock(&lock) == false, "trywrite fails while readers held");

        for (int i = 0; i < readers; i++)
            rw_spinlock_read_unlock(&lock);

        RW_TEST(lock.counter == 0, "all readers released");

        // once readers are gone, a writer can enter
        RW_TEST(rw_spinlock_trywrite_lock(&lock) == true, "trywrite succeeds after readers drain");
        rw_spinlock_write_unlock(&lock);
        RW_TEST(lock.counter == 0, "write_unlock restores free state");
    }

    // ----------------------------------------------------------------------
    // blocking read_lock path (non-contended): read_lock/read_unlock balance
    // and admit multiple holders just like tryread.
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        rw_spinlock_read_lock(&lock);
        rw_spinlock_read_lock(&lock);
        RW_TEST(rw_spinlock_trywrite_lock(&lock) == false, "trywrite fails while blocking readers held");
        rw_spinlock_read_unlock(&lock);
        rw_spinlock_read_unlock(&lock);
        RW_TEST(lock.counter == 0, "blocking readers released");
    }

    // ----------------------------------------------------------------------
    // trywrite on a free lock succeeds and records the writer; write_unlock
    // clears the writer and the writer bit.
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        RW_TEST(rw_spinlock_trywrite_lock(&lock) == true, "trywrite succeeds on free lock");
        RW_TEST(lock.writer == (uint32_t)gettid_cached(), "trywrite records the writer tid");
        rw_spinlock_write_unlock(&lock);
        RW_TEST(lock.writer == 0, "write_unlock clears writer");
        RW_TEST(lock.counter == 0, "write_unlock restores free state");
    }

    // ----------------------------------------------------------------------
    // writer exclusivity: while a writer holds the lock, neither a reader nor
    // another writer may enter.
    {
        RW_SPINLOCK lock = RW_SPINLOCK_INITIALIZER;
        rw_spinlock_write_lock(&lock);
        RW_TEST(rw_spinlock_tryread_lock(&lock) == false, "tryread fails while writer held");
        RW_TEST(rw_spinlock_trywrite_lock(&lock) == false, "second trywrite fails while writer held");
        rw_spinlock_write_unlock(&lock);

        // after release both a reader and a writer can enter again
        RW_TEST(rw_spinlock_tryread_lock(&lock) == true, "tryread succeeds after writer released");
        rw_spinlock_read_unlock(&lock);
        RW_TEST(rw_spinlock_trywrite_lock(&lock) == true, "trywrite succeeds after writer released");
        rw_spinlock_write_unlock(&lock);
        RW_TEST(lock.counter == 0, "lock free after exclusivity test");
    }

    // ----------------------------------------------------------------------
    // the deadlock fatal's holder suffix names the writer, whether it changed since the first
    // check, a self-deadlock, and the reader counts.
    {
        char buf[256];

        rw_spinlock_deadlock_holder_format(buf, sizeof(buf), 100, 200, 200, 0, 0, 0);
        RW_TEST(strcmp(buf, "[holder: writer tid=200, same at the first check, "
                            "reader count=0 (min=0 max=0 over the checks)]") == 0, "holder: same writer");

        rw_spinlock_deadlock_holder_format(buf, sizeof(buf), 100, 300, 200, 2, 1, 4);
        RW_TEST(strcmp(buf, "[holder: writer tid=300, was tid=200 at the first check, "
                            "reader count=2 (min=1 max=4 over the checks)]") == 0, "holder: writer changed");

        rw_spinlock_deadlock_holder_format(buf, sizeof(buf), 100, 100, 100, 0, 0, 0);
        RW_TEST(strcmp(buf, "[holder: writer tid=100 (this thread), same at the first check, "
                            "reader count=0 (min=0 max=0 over the checks)]") == 0, "holder: self-deadlock");

        rw_spinlock_deadlock_holder_format(buf, sizeof(buf), 100, 0, 0, 3, 3, 3);
        RW_TEST(strcmp(buf, "[holder: no writer, same at the first check, "
                            "reader count=3 (min=3 max=3 over the checks)]") == 0, "holder: readers only");

        rw_spinlock_deadlock_holder_format(buf, sizeof(buf), 100, 0, 200, 1, 0, 5);
        RW_TEST(strcmp(buf, "[holder: no writer, was tid=200 at the first check, "
                            "reader count=1 (min=0 max=5 over the checks)]") == 0, "holder: writer gone");

        rw_spinlock_deadlock_holder_format(buf, sizeof(buf), 100, 200, 0, 0, 0, 0);
        RW_TEST(strcmp(buf, "[holder: writer tid=200, no writer at the first check, "
                            "reader count=0 (min=0 max=0 over the checks)]") == 0, "holder: writer arrived");
    }

    errors += rw_spinlock_reader_registry_unittest();

    if (errors)
        fprintf(stderr, "rw-spinlock unittest: %d ERROR(S)\n", errors);
    else
        fprintf(stderr, "rw-spinlock unittest: OK\n");

    return errors;
}
