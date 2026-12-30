// SPDX-License-Identifier: GPL-3.0-or-later

#include "waitq.h"

#define MAX_USEC 512 // Maximum backoff limit in microseconds

#define WAITQ_PRIORITY_BITS 3
#define WAITQ_SEQUENCE_BITS (64 - WAITQ_PRIORITY_BITS)
#define WAITQ_SEQUENCE_MASK ((UINT64_C(1) << WAITQ_SEQUENCE_BITS) - 1)
#define WAITQ_SEQUENCE_WRAP_HALF (UINT64_C(1) << (WAITQ_SEQUENCE_BITS - 1))

_Static_assert(WAITQ_PRIO_MAX < (UINT64_C(1) << WAITQ_PRIORITY_BITS),
               "WAITQ priority bits must leave room for the no-priority sentinel");

static ALWAYS_INLINE uint64_t make_order(WAITQ_PRIORITY priority, uint64_t seqno) {
    return ((uint64_t)priority << WAITQ_SEQUENCE_BITS) | (seqno & WAITQ_SEQUENCE_MASK);
}

static ALWAYS_INLINE bool order_is_before(uint64_t current, uint64_t candidate) {
    uint64_t current_priority = current >> WAITQ_SEQUENCE_BITS;
    uint64_t candidate_priority = candidate >> WAITQ_SEQUENCE_BITS;

    if(current_priority != candidate_priority)
        return current_priority < candidate_priority;

    uint64_t diff = (current - candidate) & WAITQ_SEQUENCE_MASK;
    return diff != 0 && (diff & WAITQ_SEQUENCE_WRAP_HALF);
}

static ALWAYS_INLINE uint64_t get_our_order(WAITQ *waitq, WAITQ_PRIORITY priority) {
    uint64_t seqno = __atomic_add_fetch(&waitq->last_seqno, 1, __ATOMIC_RELAXED);
    return make_order(priority, seqno);
}

ALWAYS_INLINE void waitq_init(WAITQ *waitq) {
    spinlock_init(&waitq->spinlock);
    waitq->current_priority = WAITQ_NO_PRIORITY;
    waitq->last_seqno = 0;
}

ALWAYS_INLINE void waitq_destroy(WAITQ *wq __maybe_unused) { ; }

static ALWAYS_INLINE bool write_our_priority(WAITQ *waitq, uint64_t our_order) {
    uint64_t current = __atomic_load_n(&waitq->current_priority, __ATOMIC_RELAXED);
    if(current == our_order) return true;

    do {

        if(current != WAITQ_NO_PRIORITY && order_is_before(current, our_order))
            return false;

    } while(!__atomic_compare_exchange_n(
                &waitq->current_priority,
                &current,
                our_order,
                false,
                __ATOMIC_RELAXED,
                __ATOMIC_RELAXED));

    return true;
}

static ALWAYS_INLINE bool clear_our_priority(WAITQ *waitq, uint64_t our_order) {
    uint64_t expected = our_order;

    return
        __atomic_compare_exchange_n(
            &waitq->current_priority,
            &expected,
            WAITQ_NO_PRIORITY,
            false,
            __ATOMIC_RELAXED,
            __ATOMIC_RELAXED);
}

ALWAYS_INLINE bool waitq_try_acquire_with_trace(WAITQ *waitq, WAITQ_PRIORITY priority, const char *func __maybe_unused) {
    // Fast path for no contention - try to get the lock immediately without a sequence number
    if (__atomic_load_n(&waitq->current_priority, __ATOMIC_RELAXED) == WAITQ_NO_PRIORITY && 
        spinlock_trylock(&waitq->spinlock)) {
        waitq->writer = gettid_cached();
        return true;
    }

    // Normal path with queuing if contention exists
    uint64_t our_order = get_our_order(waitq, priority);

    bool rc = write_our_priority(waitq, our_order) && spinlock_trylock(&waitq->spinlock);
    if(rc)
        waitq->writer = gettid_cached();

    clear_our_priority(waitq, our_order);

    return rc;
}

ALWAYS_INLINE void waitq_acquire_with_trace(WAITQ *waitq, WAITQ_PRIORITY priority, const char *func) {
    // Fast path for no contention - try to get the lock immediately without a sequence number
    if (__atomic_load_n(&waitq->current_priority, __ATOMIC_RELAXED) == WAITQ_NO_PRIORITY && 
        spinlock_trylock(&waitq->spinlock)) {
        waitq->writer = gettid_cached();
        return;
    }

    // Normal path with queuing if contention exists
    uint64_t our_order = get_our_order(waitq, priority);

    size_t spins = 0;
    usec_t usec = 1;
    usec_t deadlock_timestamp = 0;

    while(true) {
        while (write_our_priority(waitq, our_order)) {
            if(spinlock_trylock(&waitq->spinlock)) {
                waitq->writer = gettid_cached();
                clear_our_priority(waitq, our_order);
                worker_spinlock_contention(func, spins);
                return;
            }

            spins++;
            if ((spins % SPINS_BEFORE_DEADLOCK_CHECK) == 0)
                spinlock_deadlock_detect(&deadlock_timestamp, "waitq", func);

            yield_the_processor();
        }

        // Back off
        spins++;
        
        // Check for deadlock every SPINS_BEFORE_DEADLOCK_CHECK iterations
        if ((spins % SPINS_BEFORE_DEADLOCK_CHECK) == 0) {
            spinlock_deadlock_detect(&deadlock_timestamp, "waitq", func);
        }
        
        microsleep(usec);
        usec = usec >= MAX_USEC ? MAX_USEC : usec * 2;
    }
}

ALWAYS_INLINE void waitq_release(WAITQ *waitq) {
    spinlock_unlock(&waitq->spinlock);
}

// --------------------------------------------------------------------------------------------------------------------

#define THREADS_PER_PRIORITY 2

#define WAITQ_TEST(condition, message) do {        \
    if(!(condition)) {                             \
        fprintf(stderr, "WAITQ TEST FAILED: %s\n", message); \
        errors++;                                  \
    }                                              \
} while(0)

// For stress test statistics
typedef struct thread_stats {
    WAITQ_PRIORITY priority;
    size_t executions;           // how many times we got through
    usec_t total_wait_time;      // total time spent waiting
    usec_t max_wait_time;        // maximum time spent waiting
} THREAD_STATS;

struct thread_args {
    THREAD_STATS *stats;
    WAITQ *wq;
    bool with_sleep;
    bool *stop_flag;
    int *holders;
    size_t *overlaps;
};

static const char *priority_to_string(WAITQ_PRIORITY p) {
    switch(p) {
        case WAITQ_PRIO_URGENT: return "URGENT";
        case WAITQ_PRIO_HIGH:   return "HIGH";
        case WAITQ_PRIO_NORMAL: return "NORMAL";
        case WAITQ_PRIO_LOW:    return "LOW";
        default:                        return "UNKNOWN";
    }
}

static int unittest_order_wrap(void) {
    int errors = 0;

    uint64_t normal_before_u32_wrap = make_order(WAITQ_PRIO_NORMAL, UINT32_MAX);
    uint64_t normal_after_u32_wrap = make_order(WAITQ_PRIO_NORMAL, (uint64_t)UINT32_MAX + 1);

    WAITQ_TEST(order_is_before(normal_before_u32_wrap, normal_after_u32_wrap),
               "same-priority order survives the old uint32 sequence boundary");
    WAITQ_TEST(!order_is_before(normal_after_u32_wrap, normal_before_u32_wrap),
               "newer same-priority order is not selected before older order at uint32 boundary");

    uint64_t normal_before_sequence_wrap = make_order(WAITQ_PRIO_NORMAL, WAITQ_SEQUENCE_MASK);
    uint64_t normal_after_sequence_wrap = make_order(WAITQ_PRIO_NORMAL, WAITQ_SEQUENCE_MASK + 1);

    WAITQ_TEST(order_is_before(normal_before_sequence_wrap, normal_after_sequence_wrap),
               "same-priority order survives the packed sequence field boundary");
    WAITQ_TEST(!order_is_before(normal_after_sequence_wrap, normal_before_sequence_wrap),
               "newer same-priority order is not selected before older order at packed sequence boundary");

    WAITQ_TEST(order_is_before(make_order(WAITQ_PRIO_URGENT, normal_after_u32_wrap),
                               make_order(WAITQ_PRIO_NORMAL, normal_before_u32_wrap)),
               "priority ordering remains stronger than FIFO ordering");
    WAITQ_TEST(make_order(WAITQ_PRIO_LOW, WAITQ_SEQUENCE_MASK) != WAITQ_NO_PRIORITY,
               "valid waitq orders cannot collide with the no-priority sentinel");

    return errors;
}

static void stress_thread(void *arg) {
    struct thread_args *args = arg;

    THREAD_STATS *stats = args->stats;
    WAITQ *wq = args->wq;
    bool with_sleep = args->with_sleep;
    bool *stop_flag = args->stop_flag;

    // stop is checked last: a thread that starts late still does one round
    do {
        usec_t waiting_since_ut = now_monotonic_usec();
        waitq_acquire(wq, stats->priority);
        usec_t wait_time = now_monotonic_usec() - waiting_since_ut;
        stats->executions++;
        stats->total_wait_time += wait_time;
        if(wait_time > stats->max_wait_time)
            stats->max_wait_time = wait_time;

        if(__atomic_add_fetch(args->holders, 1, __ATOMIC_RELAXED) != 1)
            __atomic_add_fetch(args->overlaps, 1, __ATOMIC_RELAXED);

        if(with_sleep)
            tinysleep();

        __atomic_sub_fetch(args->holders, 1, __ATOMIC_RELAXED);
        waitq_release(wq);
    } while(!__atomic_load_n(stop_flag, __ATOMIC_ACQUIRE));
}

static void print_thread_stats(THREAD_STATS *stats, size_t count, usec_t duration) {
    fprintf(stderr, "\n%-8s %12s %12s %12s %12s %12s\n",
            "PRIORITY", "EXECUTIONS", "EXEC/SEC", "AVG WAIT", "MAX WAIT", "% WAITING");

    double total_time_sec = duration / (double)USEC_PER_SEC;

    for(size_t i = 0; i < count; i++) {
        double execs_per_sec = stats[i].executions / total_time_sec;
        double avg_wait = stats[i].executions ? (double)stats[i].total_wait_time / stats[i].executions : 0;
        double percent_waiting = stats[i].total_wait_time * 100.0 / duration;

        fprintf(stderr, "%-8s %12zu %12.1f %12.1f %12"PRIu64" %12.1f%%\n",
                priority_to_string(stats[i].priority),
                stats[i].executions,
                execs_per_sec,
                avg_wait,
                stats[i].max_wait_time,
                percent_waiting);
    }
}

static int unittest_stress(unsigned stress_ms) {
    int errors = 0;
    fprintf(stderr, "\nStress testing waiting queue...\n");

    WAITQ wq = WAITQ_INITIALIZER;
    enum {
        WAITQ_STRESS_NUM_PRIORITIES = 4,
        WAITQ_STRESS_TOTAL_THREADS = WAITQ_STRESS_NUM_PRIORITIES * THREADS_PER_PRIORITY
    };

    // Test both with and without sleep
    for(int test = 0; test < 2; test++) {
        bool with_sleep = (test == 1);
        bool stop_flag = false;
        int holders = 0;
        size_t overlaps = 0;

        fprintf(stderr, "\nRunning %u ms stress test %s sleep:\n",
                stress_ms, with_sleep ? "with" : "without");

        // Prepare thread stats and args
        THREAD_STATS stats[WAITQ_STRESS_TOTAL_THREADS];
        struct thread_args thread_args[WAITQ_STRESS_TOTAL_THREADS];
        ND_THREAD *threads[WAITQ_STRESS_TOTAL_THREADS];

        fprintf(stderr, "Starting %zu threads for %u ms test %s sleep...\n",
                (size_t)WAITQ_STRESS_TOTAL_THREADS,
                stress_ms,
                with_sleep ? "with" : "without");

        // Initialize stats and create threads
        size_t thread_idx = 0;
        for(int prio = WAITQ_PRIO_URGENT; prio <= WAITQ_PRIO_LOW; prio++) {
            for(int t = 0; t < THREADS_PER_PRIORITY; t++) {
                stats[thread_idx] = (THREAD_STATS){
                    .priority = prio,
                    .executions = 0,
                    .total_wait_time = 0,
                    .max_wait_time = 0
                };
                thread_args[thread_idx] = (struct thread_args){
                    .stats = &stats[thread_idx],  // Pass pointer to stats
                    .wq = &wq,
                    .with_sleep = with_sleep,
                    .stop_flag = &stop_flag,
                    .holders = &holders,
                    .overlaps = &overlaps
                };

                char thread_name[32];
                snprintf(thread_name, sizeof(thread_name), "STRESS%d-%d", prio, t);
                threads[thread_idx] = nd_thread_create(
                    thread_name, NETDATA_THREAD_OPTION_DONT_LOG, stress_thread, &thread_args[thread_idx]);
                thread_idx++;
            }
        }

        // Let it run
        sleep_usec(stress_ms * USEC_PER_MS);

        fprintf(stderr, "Stopping threads...\n");
        __atomic_store_n(&stop_flag, true, __ATOMIC_RELEASE);

        // Wait for threads and collect stats
        fprintf(stderr, "Waiting for %zu threads to finish...\n", (size_t)WAITQ_STRESS_TOTAL_THREADS);
        for(size_t i = 0; i < WAITQ_STRESS_TOTAL_THREADS; i++)
            nd_thread_join(threads[i]);

        // Print stats
        print_thread_stats(stats, WAITQ_STRESS_TOTAL_THREADS, stress_ms * USEC_PER_MS);

        size_t executions = 0;
        for(size_t i = 0; i < WAITQ_STRESS_TOTAL_THREADS; i++)
            executions += stats[i].executions;

        WAITQ_TEST(executions, "no thread got through the waiting queue");
        WAITQ_TEST(!overlaps, "two threads were in the waiting queue at the same time");
    }

    waitq_destroy(&wq);
    return errors;
}

int unittest_waiting_queue(unsigned stress_ms) {
   int errors = unittest_order_wrap();
   errors += unittest_stress(stress_ms);
   return errors;
}
