// SPDX-License-Identifier: GPL-3.0-or-later

#include "libnetdata/libnetdata.h"

#define MAX_USEC 512 // Maximum backoff limit in microseconds

#define WRITER_BIT (1U << 31)
#define READER_MASK (~WRITER_BIT)

// Embedded in every DICTIONARY (twice) and every RRDSET: it must not grow.
_Static_assert(sizeof(RW_SPINLOCK) == 8, "RW_SPINLOCK must stay 8 bytes");

// ----------------------------------------------------------------------------
// Holder-aware deadlock detection for rw-spinlocks.
//
// The plain spinlock_deadlock_detect() can only name the WAITER, because it never sees the lock.
// That is why the fleet's 3600s rw-spinlock aborts are un-triagable: they identify the victim and
// say nothing about who held the lock.
//
// RW_SPINLOCK already stores the write holder's tid, so naming it costs nothing. Readers, however,
// are anonymous (the lock keeps only an aggregate count), and growing RW_SPINLOCK is not an option:
// it is embedded in every DICTIONARY (twice) and every RRDSET. So everything else we need is
// accumulated on the WAITER'S OWN STACK, exactly like the pre-existing deadlock_timestamp local:
//
//   - the reader count, with its min/max over the deadlock checks;
//   - the writer tid at the first check, to compare with the one at timeout.
//
// These are samples taken once per deadlock check (about a minute apart once backed off), so the
// message reports them and leaves the conclusion to the reader:
//   - the reader count includes readers caught mid-attempt (they increment, see a writer, undo);
//   - writer is 0 while a waiting writer has only flicked WRITER_BIT on, and briefly during unlock;
//   - the same tid at both checks does not prove one uninterrupted hold.
//
// Zero bytes added to the lock. The reader registry below (which names the holders) adds a push to every
// successful read lock and a pop to every read unlock: about 0.2-1.4 ns per lock/unlock pair, measured.
typedef struct rw_spinlock_wait {
    usec_t timestamp;       // when we first noticed we were spinning (0 = not seeded yet)
    uint32_t first_writer;  // rw_spinlock->writer as sampled at that moment
    uint32_t readers_min;
    uint32_t readers_max;
} RW_SPINLOCK_WAIT;

#define RW_SPINLOCK_WAIT_INIT (RW_SPINLOCK_WAIT){ 0 }

void rw_spinlock_deadlock_holder_format(char *dst, size_t dst_size,
                                        uint32_t self, uint32_t writer, uint32_t first_writer,
                                        uint32_t readers, uint32_t readers_min, uint32_t readers_max) {
    char now_txt[40], first_txt[48];

    if (writer)
        snprintfz(now_txt, sizeof(now_txt), "writer tid=%u%s", writer, writer == self ? " (this thread)" : "");
    else
        snprintfz(now_txt, sizeof(now_txt), "no writer");

    if (writer == first_writer)
        snprintfz(first_txt, sizeof(first_txt), "same at the first check");
    else if (first_writer)
        snprintfz(first_txt, sizeof(first_txt), "was tid=%u at the first check", first_writer);
    else
        snprintfz(first_txt, sizeof(first_txt), "no writer at the first check");

    snprintfz(dst, dst_size, "[holder: %s, %s, reader count=%u (min=%u max=%u over the checks)]",
              now_txt, first_txt, readers, readers_min, readers_max);
}

// ----------------------------------------------------------------------------
// Reader registry: which threads hold which rw-spinlocks for reading.
//
// The lock keeps only an aggregate reader count, and it must stay 8 bytes, so the readers are recorded on the
// thread side instead: each thread that ever takes a read lock claims one row of a static, process-lifetime table and
// keeps there a stack of the read locks it currently holds (one entry per acquisition, so recursion takes one entry
// per level). Only the deadlock detector reads the table, when it is about to abort.
//
// - Locks are mostly released in reverse order, so lock is a push and unlock usually pops the top; an out-of-order
//   unlock removes its entry from deeper in the stack.
// - Only the owning thread writes its row; the entries are published with relaxed atomics so the detector can sample
//   them. A row's tid is published, followed by a full fence, before the row's first entry; the detector reads the tid
//   before and after the entries and skips the row if it changed, so it does not pair one owner's tid with the next
//   owner's lock when a row is reused.
// - A thread holding more than RW_READERS_SLOTS read locks does not record the extra ones, and an unlock that finds no
//   entry for its lock is ignored. So a thread never has more entries for a lock than read holds of it: the stack can
//   miss a holder, never name a wrong one. This assumes a read lock is released by the thread that took it, as all
//   callers do; a read lock handed over to another thread to release would stay recorded on the first one.
// - Each row has its own cache lines: rows written by different threads on every lock must not share one.
// - Rows are claimed on the first read lock (so libuv pool workers, which are not ND_THREADs, are covered too) and
//   retired by a pthread key destructor when the thread exits. The table never frees memory, so a racing detector
//   cannot touch freed memory.
// - The real lock operations never depend on this bookkeeping.

#define RW_READERS_ROWS 1024
#define RW_READERS_SLOTS 8

typedef struct rw_reader_row {
    uint32_t in_use;    // claimed (acquire) / released (release)
    uint32_t tid;
    uint32_t depth;     // owner only: entries in use in held[]
    RW_SPINLOCK *held[RW_READERS_SLOTS];  // published for the detector
} __attribute__((aligned(128))) RW_READER_ROW;

static RW_READER_ROW rw_readers[RW_READERS_ROWS];
static pthread_key_t rw_readers_key;
static bool rw_readers_enabled = false;
static bool rw_readers_init_done = false;

// a thread whose row could not be claimed, or that is exiting, records nothing
#define RW_READER_DISABLED ((RW_READER_ROW *)1)
static __thread RW_READER_ROW *rw_reader_me = NULL;

static void rw_reader_row_clear(RW_READER_ROW *row) {
    for(size_t i = 0; i < RW_READERS_SLOTS; i++)
        __atomic_store_n(&row->held[i], NULL, __ATOMIC_RELAXED);
    row->depth = 0;
}

// pthread key destructor: the thread is exiting
static void rw_readers_thread_exit(void *ptr) {
    RW_READER_ROW *row = ptr;

    // anything a later destructor locks is not recorded, and cannot write to a row somebody else may own by then
    rw_reader_me = RW_READER_DISABLED;

    rw_reader_row_clear(row);
    __atomic_store_n(&row->tid, 0, __ATOMIC_RELAXED);
    __atomic_store_n(&row->in_use, 0, __ATOMIC_RELEASE);
}

#if !defined(OS_WINDOWS)
// The child of a fork has only the forking thread: drop every other row, and give the surviving row the child's tid.
static void rw_readers_atfork_child(void) {
    RW_READER_ROW *me = rw_reader_me;
    pid_t tid = gettid_uncached();

    for(size_t r = 0; r < RW_READERS_ROWS; r++) {
        RW_READER_ROW *row = &rw_readers[r];
        // retired rows are already clear: do not write (and copy) the pages of the whole table in every child
        if(row == me || !__atomic_load_n(&row->in_use, __ATOMIC_RELAXED))
            continue;

        rw_reader_row_clear(row);
        __atomic_store_n(&row->tid, 0, __ATOMIC_RELAXED);
        __atomic_store_n(&row->in_use, 0, __ATOMIC_RELAXED);
    }

    if(me && me != RW_READER_DISABLED)
        __atomic_store_n(&me->tid, (uint32_t)tid, __ATOMIC_RELAXED);
}
#endif

// before main(), while the process is still single-threaded
static void __attribute__((constructor)) rw_readers_init(void) {
    if(pthread_key_create(&rw_readers_key, rw_readers_thread_exit) == 0
#if !defined(OS_WINDOWS)
       && pthread_atfork(NULL, NULL, rw_readers_atfork_child) == 0
#endif
       )
        rw_readers_enabled = true;

    rw_readers_init_done = true;
}

static NEVER_INLINE RW_READER_ROW *rw_reader_claim(void) {
    if(!rw_readers_enabled) {
        // before our constructor (a read lock in another constructor), try again on the next read lock
        if(rw_readers_init_done)
            rw_reader_me = RW_READER_DISABLED;
        return RW_READER_DISABLED;
    }

    // a thread that cannot claim a row (all taken, or the key cannot be set) is not recorded for its lifetime:
    // retrying would scan the whole table on every read lock
    rw_reader_me = RW_READER_DISABLED;

    for(size_t r = 0; r < RW_READERS_ROWS; r++) {
        RW_READER_ROW *row = &rw_readers[r];
        uint32_t expected = 0;

        if(__atomic_load_n(&row->in_use, __ATOMIC_RELAXED) ||
           !__atomic_compare_exchange_n(&row->in_use, &expected, 1, false, __ATOMIC_ACQUIRE, __ATOMIC_RELAXED))
            continue;

        if(pthread_setspecific(rw_readers_key, row) != 0) {
            __atomic_store_n(&row->in_use, 0, __ATOMIC_RELEASE);
            return RW_READER_DISABLED;
        }

        rw_reader_row_clear(row);
        __atomic_store_n(&row->tid, (uint32_t)gettid_cached(), __ATOMIC_RELEASE);
        // the tid is visible before any entry of this owner (see rw_spinlock_readers_sample())
        __atomic_thread_fence(__ATOMIC_SEQ_CST);
        rw_reader_me = row;
        return row;
    }

    // all rows taken: this thread is not attributable
    return RW_READER_DISABLED;
}

static ALWAYS_INLINE void rw_reader_add(RW_SPINLOCK *rw_spinlock) {
    RW_READER_ROW *me = rw_reader_me;
    if(unlikely(!me))
        me = rw_reader_claim();

    if(unlikely(me == RW_READER_DISABLED || me->depth >= RW_READERS_SLOTS))
        return;

    __atomic_store_n(&me->held[me->depth], rw_spinlock, __ATOMIC_RELAXED);
    me->depth++;
}

static NEVER_INLINE void rw_reader_del_out_of_order(RW_READER_ROW *me, RW_SPINLOCK *rw_spinlock) {
    uint32_t depth = me->depth;

    for(uint32_t i = depth; i > 0; i--) {
        if(__atomic_load_n(&me->held[i - 1], __ATOMIC_RELAXED) != rw_spinlock)
            continue;

        for(uint32_t j = i - 1; j + 1 < depth; j++)
            __atomic_store_n(&me->held[j], __atomic_load_n(&me->held[j + 1], __ATOMIC_RELAXED), __ATOMIC_RELAXED);

        __atomic_store_n(&me->held[depth - 1], NULL, __ATOMIC_RELAXED);
        me->depth = depth - 1;
        return;
    }

    // not recorded: it was taken while the stack was full
}

// called before the real reader decrement, so a released lock is never left published
static ALWAYS_INLINE void rw_reader_del(RW_SPINLOCK *rw_spinlock) {
    RW_READER_ROW *me = rw_reader_me;
    if(unlikely(!me || me == RW_READER_DISABLED || !me->depth))
        return;

    uint32_t top = me->depth - 1;
    if(likely(__atomic_load_n(&me->held[top], __ATOMIC_RELAXED) == rw_spinlock)) {
        __atomic_store_n(&me->held[top], NULL, __ATOMIC_RELAXED);
        me->depth = top;
    }
    else
        rw_reader_del_out_of_order(me, rw_spinlock);
}

// The tids of the threads currently recorded as holding this lock for reading. The calling thread, if it holds it,
// is reported through *self_holds and not listed. Returns the number of other holders found; at most max of them
// are written to tids.
size_t rw_spinlock_readers_sample(RW_SPINLOCK *rw_spinlock, uint32_t *tids, size_t max, bool *self_holds) {
    RW_READER_ROW *me = rw_reader_me;
    size_t found = 0;
    *self_holds = false;

    for(size_t r = 0; r < RW_READERS_ROWS; r++) {
        RW_READER_ROW *row = &rw_readers[r];
        if(!__atomic_load_n(&row->in_use, __ATOMIC_RELAXED))
            continue;

        uint32_t tid = __atomic_load_n(&row->tid, __ATOMIC_RELAXED);
        __atomic_thread_fence(__ATOMIC_ACQUIRE);

        bool holds = false;
        for(size_t i = 0; i < RW_READERS_SLOTS; i++) {
            if(__atomic_load_n(&row->held[i], __ATOMIC_RELAXED) == rw_spinlock) {
                holds = true;
                break;
            }
        }
        if(!holds)
            continue;

        if(row == me) {
            *self_holds = true;
            continue;
        }

        // the row was retired or reused while we read it: the entry may not be this tid's
        __atomic_thread_fence(__ATOMIC_ACQUIRE);
        if(!tid || __atomic_load_n(&row->tid, __ATOMIC_RELAXED) != tid)
            continue;

        if(found < max)
            tids[found] = tid;
        found++;
    }

    return found;
}

// "tid=N 'name' S wchan" on Linux (each field only when available), "tid=N" elsewhere
void rw_spinlock_describe_thread(char *dst, size_t dst_size, uint32_t tid) {
    int saved_errno = errno;
    snprintfz(dst, dst_size, "tid=%u", tid);

#if defined(OS_LINUX)
    char path[64];
    snprintfz(path, sizeof(path), "/proc/self/task/%u", tid);
    int dfd = open(path, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if(dfd == -1) {
        if(errno == ENOENT)
            snprintfz(dst, dst_size, "tid=%u (gone)", tid);
        errno = saved_errno;
        return;
    }

    char name[32] = "", wchan[48] = "";
    char state = 0;

    char buf[512];
    int fd = openat(dfd, "stat", O_RDONLY | O_CLOEXEC);
    if(fd != -1) {
        ssize_t n = read(fd, buf, sizeof(buf) - 1);
        close(fd);
        if(n > 0) {
            buf[n] = '\0';
            // "<tid> (<name>) <state> ...": the name may contain anything, so take it up to the LAST ')'
            char *open_paren = strchr(buf, '(');
            char *close_paren = strrchr(buf, ')');
            if(open_paren && close_paren && close_paren > open_paren && close_paren[1] == ' ' && close_paren[2] &&
               isalpha((unsigned char)close_paren[2])) {
                size_t len = MIN((size_t)(close_paren - open_paren - 1), sizeof(name) - 1);
                for(size_t i = 0; i < len; i++) {
                    char c = open_paren[1 + i];
                    // the name is printed in quotes: no quotes or control characters
                    name[i] = (isprint((unsigned char)c) && c != '\'') ? c : '_';
                }
                name[len] = '\0';
                state = close_paren[2];
            }
        }
    }

    fd = openat(dfd, "wchan", O_RDONLY | O_CLOEXEC);
    if(fd != -1) {
        ssize_t n = read(fd, wchan, sizeof(wchan) - 1);
        close(fd);
        wchan[n > 0 ? n : 0] = '\0';
        for(char *s = wchan; *s ; s++)
            if(!isalnum((unsigned char)*s) && *s != '_' && *s != '.') { *s = '\0'; break; }
        if(strcmp(wchan, "0") == 0)
            wchan[0] = '\0';
    }

    close(dfd);

    char state_txt[3] = "";
    if(state) {
        state_txt[0] = ' ';
        state_txt[1] = state;
    }

    snprintfz(dst, dst_size, "tid=%u%s%s%s%s%s%s", tid,
              *name ? " '" : "", name, *name ? "'" : "",
              state_txt,
              *wchan ? " " : "", wchan);
#endif

    errno = saved_errno;
}

// Append " <entry>" to dst only if the whole entry fits (keeping room for the closing text); false otherwise.
static bool rw_spinlock_append_entry(char *dst, size_t dst_size, size_t *len, const char *entry, size_t reserve) {
    size_t n = strlen(entry);
    if(*len + n + reserve >= dst_size)
        return false;

    memcpy(&dst[*len], entry, n);
    *len += n;
    dst[*len] = '\0';
    return true;
}

// The part after "[holder: ...]": who the writer is, or which threads hold the lock for reading.
void rw_spinlock_deadlock_holder_details(char *dst, size_t dst_size, RW_SPINLOCK *rw_spinlock,
                                         uint32_t self, uint32_t writer) {
    char entry[128];
    size_t len = 0;
    dst[0] = '\0';

    if(writer && writer != self) {
        char thread[96];
        rw_spinlock_describe_thread(thread, sizeof(thread), writer);
        snprintfz(entry, sizeof(entry), " [writer %s]", thread);
        rw_spinlock_append_entry(dst, dst_size, &len, entry, 0);
    }

    if(writer)
        return;

    uint32_t tids[2];
    bool self_holds;
    size_t found = rw_spinlock_readers_sample(rw_spinlock, tids, _countof(tids), &self_holds);

    if(!found && !self_holds) {
        rw_spinlock_append_entry(dst, dst_size, &len, " [readers: none recorded]", 0);
        return;
    }

    // room kept for " +NNN more]"
    const size_t reserve = 12;
    size_t shown = 0, listed = 0;

    if(!rw_spinlock_append_entry(dst, dst_size, &len, " [readers:", reserve))
        return;

    if(self_holds) {
        snprintfz(entry, sizeof(entry), " tid=%u (this thread)", self);
        if(rw_spinlock_append_entry(dst, dst_size, &len, entry, reserve))
            listed++;
    }

    for(size_t i = 0; i < MIN(found, _countof(tids)); i++) {
        char thread[96];
        rw_spinlock_describe_thread(thread, sizeof(thread), tids[i]);
        snprintfz(entry, sizeof(entry), "%s %s", listed ? "," : "", thread);
        if(!rw_spinlock_append_entry(dst, dst_size, &len, entry, reserve))
            break;
        listed++;
        shown++;
    }

    if(found > shown)
        snprintfz(&dst[len], dst_size - len, " +%zu more]", found - shown);
    else
        snprintfz(&dst[len], dst_size - len, "]");
}

// Out of line: the inlined lock functions keep only the call, not the message buffers.
static NEVER_INLINE void rw_spinlock_deadlock_detect(RW_SPINLOCK_WAIT *w, const char *type, const char *func,
                                                     RW_SPINLOCK *rw_spinlock, uint32_t readers_now) {
    // Can be stale by the time we print it; it is only ever printed, never dereferenced.
    uint32_t writer_now = __atomic_load_n(&rw_spinlock->writer, __ATOMIC_RELAXED);

    if (!w->timestamp) {
        w->timestamp = now_monotonic_usec();
        w->first_writer = writer_now;
        w->readers_min = readers_now;
        w->readers_max = readers_now;
        return;
    }

    if (readers_now < w->readers_min) w->readers_min = readers_now;
    if (readers_now > w->readers_max) w->readers_max = readers_now;

    usec_t now = now_monotonic_usec();
    if (now - w->timestamp < SPINLOCK_DEADLOCK_TIMEOUT_SEC * USEC_PER_SEC)
        return;

    int64_t waited_s = (int64_t)((now - w->timestamp) / USEC_PER_SEC);

    uint32_t self = (uint32_t)gettid_cached();

    char holder[256];
    rw_spinlock_deadlock_holder_format(holder, sizeof(holder),
                                       self, writer_now, w->first_writer,
                                       readers_now, w->readers_min, w->readers_max);

    char msg[RW_SPINLOCK_DEADLOCK_MESSAGE_MAX];
    int prefix = snprintfz(msg, sizeof(msg), "DEADLOCK DETECTED: %s in function '%s' could not be acquired for %"PRIi64" seconds %s",
                           type, func, waited_s, holder);

    // the details get whatever room the persisted fatal message has left
    if(prefix > 0 && (size_t)prefix < sizeof(msg) - 1)
        rw_spinlock_deadlock_holder_details(&msg[prefix], sizeof(msg) - (size_t)prefix, rw_spinlock, self, writer_now);

    fatal("%s", msg);
}

// ----------------------------------------------------------------------------
// rw_spinlock implementation

void rw_spinlock_init_with_trace(RW_SPINLOCK *rw_spinlock, const char *func __maybe_unused) {
    rw_spinlock->writer = 0;
    rw_spinlock->counter = 0;
}

ALWAYS_INLINE bool rw_spinlock_tryread_lock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func) {
    size_t spins = 0;

    uint32_t val = __atomic_add_fetch(&rw_spinlock->counter, 1, __ATOMIC_ACQUIRE);

    // Check if a writer holds the lock
    if (val & WRITER_BIT) {
        // Undo our increment and fail
        __atomic_sub_fetch(&rw_spinlock->counter, 1, __ATOMIC_RELEASE);
        return false;
    }

    rw_reader_add(rw_spinlock);
    worker_spinlock_contention(func, spins);
    nd_thread_rwspinlock_read_locked();
    return true;
}

ALWAYS_INLINE void rw_spinlock_read_lock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func) {
    size_t spins = 0;
    usec_t usec = 1;
    RW_SPINLOCK_WAIT wait = RW_SPINLOCK_WAIT_INIT;

    while (true) {
        // Optimistically increment reader count
        uint32_t val = __atomic_add_fetch(&rw_spinlock->counter, 1, __ATOMIC_ACQUIRE);

        // Check if a writer holds the lock
        if (!(val & WRITER_BIT)) {
            // no writer, we are in
            rw_reader_add(rw_spinlock);
            worker_spinlock_contention(func, spins);
            nd_thread_rwspinlock_read_locked();
            return;
        }

        // Undo our increment and retry
        __atomic_sub_fetch(&rw_spinlock->counter, 1, __ATOMIC_RELEASE);

        spins++;
        
        // Check for deadlock every SPINS_BEFORE_DEADLOCK_CHECK iterations
        if ((spins % SPINS_BEFORE_DEADLOCK_CHECK) == 0) {
            // val still carries the reader count we observed before undoing our own increment;
            // subtract ourselves so the number describes the other threads counted in the lock.
            uint32_t readers = (val & READER_MASK);
            rw_spinlock_deadlock_detect(&wait, "rw-spinlock read lock", func, rw_spinlock,
                                        readers ? readers - 1 : 0);
        }

        microsleep(usec);
        usec = usec >= MAX_USEC ? MAX_USEC : usec * 2;
    }
}

ALWAYS_INLINE void rw_spinlock_read_unlock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func __maybe_unused) {
    rw_reader_del(rw_spinlock);
    __atomic_sub_fetch(&rw_spinlock->counter, 1, __ATOMIC_RELEASE);
    nd_thread_rwspinlock_read_unlocked();
}

ALWAYS_INLINE bool rw_spinlock_trywrite_lock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func) {
    // Optimistically set writer bit
    uint32_t old = __atomic_fetch_or(&rw_spinlock->counter, WRITER_BIT, __ATOMIC_ACQUIRE);

    if(old == 0) {
        __atomic_store_n(&rw_spinlock->writer, (uint32_t)gettid_cached(), __ATOMIC_RELAXED);
        worker_spinlock_contention(func, 0);
        nd_thread_rwspinlock_write_locked();
        return true;
    }

    // Check if we were the only one
    if (old & WRITER_BIT) {
        // there is a writer inside (keep the writer bit there)
    }
    else /* if ((old & READER_MASK) != 0) */ {
        // there are readers inside, remove the writer bit we added
        __atomic_and_fetch(&rw_spinlock->counter, ~WRITER_BIT, __ATOMIC_RELEASE);
    }

    return false;
}

ALWAYS_INLINE void rw_spinlock_write_lock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func) {
    size_t spins = 0;
    usec_t usec = 1;
    RW_SPINLOCK_WAIT wait = RW_SPINLOCK_WAIT_INIT;
    uint32_t readers_seen = 0;

    while (1) {
        // Optimistically set writer bit
        uint32_t old = __atomic_fetch_or(&rw_spinlock->counter, WRITER_BIT, __ATOMIC_ACQUIRE);

        // Check if we were the only one
        if (old == 0) {
            __atomic_store_n(&rw_spinlock->writer, (uint32_t)gettid_cached(), __ATOMIC_RELAXED);
            worker_spinlock_contention(func, spins);
            nd_thread_rwspinlock_write_locked();
            return;
        }

        // Check if we were the only one
        if (old & WRITER_BIT) {
            // there is a writer inside (keep the writer bit there)
        }
        else /* if ((old & READER_MASK) != 0) */ {
            // there are readers inside, remove the writer bit we added
            __atomic_and_fetch(&rw_spinlock->counter, ~WRITER_BIT, __ATOMIC_RELEASE);
        }

        readers_seen = (old & READER_MASK);
        spins++;

        // Check for deadlock every SPINS_BEFORE_DEADLOCK_CHECK iterations
        if ((spins % SPINS_BEFORE_DEADLOCK_CHECK) == 0) {
            rw_spinlock_deadlock_detect(&wait, "rw-spinlock write lock", func, rw_spinlock, readers_seen);
        }
        
        microsleep(usec);
        usec = usec >= MAX_USEC ? MAX_USEC : usec * 2;
    }
}

ALWAYS_INLINE void rw_spinlock_write_unlock_with_trace(RW_SPINLOCK *rw_spinlock, const char *func __maybe_unused) {
    __atomic_store_n(&rw_spinlock->writer, 0, __ATOMIC_RELAXED);
    __atomic_and_fetch(&rw_spinlock->counter, ~WRITER_BIT, __ATOMIC_RELEASE);
    nd_thread_rwspinlock_write_unlocked();
}
