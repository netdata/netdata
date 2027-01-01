// SPDX-License-Identifier: GPL-3.0-or-later

#include <daemon/main.h>
#include "libuv_workers.h"

_Static_assert(UV_EVENT_MAX <= WORKER_UTILIZATION_MAX_JOB_TYPES,
               "event_loop_job ids must fit in WORKER_UTILIZATION_MAX_JOB_TYPES");

static void register_libuv_worker_jobs_internal(void) {
    signals_block_all_except_deadly();

    // make sure we have the right thread id
    gettid_uncached();

    // name the thread first: worker_register() takes the thread name as the worker's tag
    static int workers = 0;
    int worker_id = __atomic_add_fetch(&workers, 1, __ATOMIC_RELAXED);

    char buf[NETDATA_THREAD_TAG_MAX + 1];
    snprintfz(buf, NETDATA_THREAD_TAG_MAX, "UV_WORKER[%d]", worker_id);
    uv_thread_set_name_np(buf);

    worker_register("LIBUV");
    register_libuv_worker_job_names();
}

// The job names of the UV_EVENT_* ids. Also used by threads outside the libuv pool that run the same
// work (data queries moved off the pool), so their job time is attributed the same way. Registering
// the names does NOT make a thread a libuv pool thread (see libuv_worker_thread_is_current()).
void register_libuv_worker_job_names(void) {
    // generic
    worker_register_job_name(UV_EVENT_WORKER_INIT, "worker init");

    // query related
    worker_register_job_name(UV_EVENT_DBENGINE_QUERY, "query");
    worker_register_job_name(UV_EVENT_DBENGINE_EXTENT_CACHE_LOOKUP, "extent cache");
    worker_register_job_name(UV_EVENT_DBENGINE_EXTENT_MMAP, "extent mmap");
    worker_register_job_name(UV_EVENT_DBENGINE_EXTENT_DECOMPRESSION, "extent decompression");
    worker_register_job_name(UV_EVENT_DBENGINE_EXTENT_PAGE_LOOKUP, "page lookup");
    worker_register_job_name(UV_EVENT_DBENGINE_EXTENT_PAGE_POPULATION, "page populate");
    worker_register_job_name(UV_EVENT_DBENGINE_EXTENT_PAGE_ALLOCATION, "page allocate");
    // Weights
    worker_register_job_name(UV_EVENT_WEIGHTS_CALCULATION, "weights calculation");

    // flushing related
    worker_register_job_name(UV_EVENT_DBENGINE_FLUSH_MAIN_CACHE, "flush main");
    worker_register_job_name(UV_EVENT_DBENGINE_EXTENT_WRITE, "extent write");
    worker_register_job_name(UV_EVENT_DBENGINE_FLUSHED_TO_OPEN, "flushed to open");

    // datafile full
    worker_register_job_name(UV_EVENT_DBENGINE_JOURNAL_INDEX, "jv2 indexing");

    // db rotation related
    worker_register_job_name(UV_EVENT_DBENGINE_DATAFILE_DELETE_WAIT, "datafile delete wait");
    worker_register_job_name(UV_EVENT_DBENGINE_DATAFILE_DELETE, "datafile deletion");
    worker_register_job_name(UV_EVENT_DBENGINE_FIND_ROTATED_METRICS, "find rotated metrics");
    worker_register_job_name(UV_EVENT_DBENGINE_FIND_REMAINING_RETENTION, "find remaining retention");
    worker_register_job_name(UV_EVENT_DBENGINE_POPULATE_MRG, "update retention");

    // other dbengine events
    worker_register_job_name(UV_EVENT_DBENGINE_BUFFERS_CLEANUP, "dbengine buffers cleanup");
    worker_register_job_name(UV_EVENT_DBENGINE_FLUSH_DIRTY, "dbengine flush dirty");
    worker_register_job_name(UV_EVENT_DBENGINE_QUIESCE, "dbengine quiesce");
    worker_register_job_name(UV_EVENT_DBENGINE_SHUTDOWN, "dbengine shutdown");
    worker_register_job_name(UV_EVENT_DBENGINE_MRG_LOAD, "jv2 mrg load");

    // metadata
    worker_register_job_name(UV_EVENT_HOST_CONTEXT_LOAD, "metadata load host context");
    worker_register_job_name(UV_EVENT_METADATA_STORE, "metadata store pass");
    worker_register_job_name(UV_EVENT_METADATA_ML_LOAD, "metadata load ml models");
    worker_register_job_name(UV_EVENT_CTX_CLEANUP_SCHEDULE, "metadata ctx cleanup schedule");
    worker_register_job_name(UV_EVENT_CTX_CLEANUP, "metadata ctx cleanup");
    worker_register_job_name(UV_EVENT_CHART_LABEL_CLEANUP, "metadata chart label cleanup");
    worker_register_job_name(UV_EVENT_UUID_DELETION, "metadata dimension deletion");
    worker_register_job_name(UV_EVENT_DIMENSION_CLEANUP, "metadata dimension cleanup");
    worker_register_job_name(UV_EVENT_CHART_CLEANUP, "metadata chart cleanup");
    worker_register_job_name(UV_EVENT_STORE_HOST, "metadata store host");
    worker_register_job_name(UV_EVENT_STORE_CHART, "metadata store chart");
    worker_register_job_name(UV_EVENT_STORE_DIMENSION, "metadata store dimension");

    // aclk_sync
    worker_register_job_name(UV_EVENT_ACLK_NODE_INFO, "aclk host node info");
    worker_register_job_name(UV_EVENT_ACLK_ALERT_PUSH, "aclk alert push");
    worker_register_job_name(UV_EVENT_ACLK_QUERY_EXECUTE, "aclk query execute");
    // aclk
    worker_register_job_name(UV_EVENT_CTX_STOP_STREAMING, "ctx stop streaming");
    worker_register_job_name(UV_EVENT_CTX_CHECKPOINT, "ctx version check");
    worker_register_job_name(UV_EVENT_ALARM_PROVIDE_CFG, "send alarm config");
    worker_register_job_name(UV_EVENT_ALARM_SNAPSHOT, "alert snapshot");
    worker_register_job_name(UV_EVENT_REGISTER_NODE, "register node");
    worker_register_job_name(UV_EVENT_UPDATE_NODE_COLLECTORS, "update collectors");
    worker_register_job_name(UV_EVENT_UPDATE_NODE_INFO, "send node info");
    worker_register_job_name(UV_EVENT_UPDATE_NODE_MANIFEST, "send node manifest");
    worker_register_job_name(UV_EVENT_CTX_SEND_SNAPSHOT, "ctx send snapshot");
    worker_register_job_name(UV_EVENT_CTX_SEND_SNAPSHOT_UPD, "ctx send update");
    worker_register_job_name(UV_EVENT_NODE_STATE_UPDATE, "node state update");
    worker_register_job_name(UV_EVENT_SEND_NODE_INSTANCES, "send node instances");
    worker_register_job_name(UV_EVENT_ALERT_START_STREAMING, "alert start streaming");
    worker_register_job_name(UV_EVENT_ALERT_CHECKPOINT, "alert checkpoint");
    worker_register_job_name(UV_EVENT_CREATE_NODE_INSTANCE, "create node instance");
    worker_register_job_name(UV_EVENT_UNREGISTER_NODE, "unregister node locally");

    // netdatacli
    worker_register_job_name(UV_EVENT_SCHEDULE_CMD, "schedule command");

    // health (per-host alert processing on worker threads)
    worker_register_job_name(UV_EVENT_HEALTH_HOST_LOCK, "health host lock");
    worker_register_job_name(UV_EVENT_HEALTH_DB_QUERY, "health db lookup");
    worker_register_job_name(UV_EVENT_HEALTH_CALC_EVAL, "health calc eval");
    worker_register_job_name(UV_EVENT_HEALTH_WARNING_EVAL, "health warning eval");
    worker_register_job_name(UV_EVENT_HEALTH_CRITICAL_EVAL, "health critical eval");
    worker_register_job_name(UV_EVENT_HEALTH_ALARM_LOG_ENTRY, "health alert log entry");
    worker_register_job_name(UV_EVENT_HEALTH_ALARM_LOG_PROCESS, "health alert log process");
    worker_register_job_name(UV_EVENT_HEALTH_ALARM_LOG_QUEUE, "health alert log queue");
    worker_register_job_name(UV_EVENT_HEALTH_DELAYED_INIT_RRDSET, "health rrdset init");
    worker_register_job_name(UV_EVENT_HEALTH_CLEANUP, "health log cleanup");

    // maintenance
    worker_register_job_name(UV_EVENT_CLEANUP_OBSOLETE_CHARTS, "cleanup obsolete charts");
    worker_register_job_name(UV_EVENT_ARCHIVE_CHART_DIMENSIONS, "archive chart dimensions");
    worker_register_job_name(UV_EVENT_ARCHIVE_DIMENSION, "archive dimension");
    worker_register_job_name(UV_EVENT_CLEANUP_ORPHAN_HOSTS, "cleanup orphan hosts");
    worker_register_job_name(UV_EVENT_CLEANUP_OBSOLETE_CHARTS_ON_HOSTS, "cleanup obsolete charts on all hosts");
    worker_register_job_name(UV_EVENT_FREE_HOST, "free host");
    worker_register_job_name(UV_EVENT_FREE_CHART, "free chart");
    worker_register_job_name(UV_EVENT_FREE_DIMENSION, "free dimension");

}

// every libuv pool work callback calls register_libuv_worker_jobs(),
// so this is true exactly on the threads of the (process-wide) libuv pool
static __thread bool libuv_worker_registered = false;

// Register workers
ALWAYS_INLINE
void register_libuv_worker_jobs() {
    if(likely(libuv_worker_registered))
        return;

    libuv_worker_registered = true;
    register_libuv_worker_jobs_internal();
}

bool libuv_worker_thread_is_current(void) {
    return libuv_worker_registered;
}

void libuv_close_callback(uv_handle_t *handle, void *data __maybe_unused)
{
    // Only close handles that aren't already closing
    if (!uv_is_closing(handle)) {
        if (handle->type == UV_TIMER) {
            uv_timer_stop((uv_timer_t *)handle);
        }
        uv_close(handle, NULL);
    }
}

// Initialize the worker pool
void init_worker_pool(WorkerPool *pool) {
    for (int i = 0; i < MAX_ACTIVE_WORKERS; i++) {
        pool->workers[i].allocated = false;
        pool->free_stack[i] = i;  // Fill the stack with indices
    }
    pool->top = MAX_ACTIVE_WORKERS;  // All workers are initially free
}

// Get a worker from the pool
// Needs to be called from the uv event loop thread
worker_data_t *get_worker(WorkerPool *pool) {
    worker_data_t *worker;
    if (pool->top == 0) {
        worker = callocz(1, sizeof(worker_data_t));
        worker->allocated = true;  // Mark as allocated
    } else {
        int index = pool->free_stack[--pool->top]; // Pop from stack
        worker = &pool->workers[index];
    }
    worker->request.data = worker;
    return worker;
}

// Return a worker for reuse
void return_worker(WorkerPool *pool, worker_data_t *worker) {
    if (unlikely(worker->allocated)) {
        freez(worker);
        return;
    }

    int index = (int) (worker - pool->workers);
    if (index < 0 || index >= MAX_ACTIVE_WORKERS) {
        return;  // Invalid worker (should not happen)
    }
    pool->free_stack[pool->top++] = index;  // Push index back to stack
}

// Initialize the command pool
void init_cmd_pool(CmdPool *pool, int size) {
    pool->buffer = mallocz(sizeof(cmd_data_t) * size);

    pool->size = size;
    pool->head = 0;
    pool->tail = 0;
    pool->count = 0;
    pool->closed = false;
    pool->producers = 0;

    fatal_assert(0 == netdata_mutex_init(&pool->lock));
    fatal_assert(0 == netdata_cond_init(&pool->not_full));
    fatal_assert(0 == netdata_cond_init(&pool->no_producers));
}

// Drops one producer reference. Caller holds pool->lock.
static inline void cmd_pool_producer_left___while_locked(CmdPool *pool)
{
    if (pool->producers > 0 && --pool->producers == 0)
        netdata_cond_broadcast(&pool->no_producers);
}

bool cmd_pool_producer_enter(CmdPool *pool)
{
    netdata_mutex_lock(&pool->lock);

    if (pool->closed) {
        netdata_mutex_unlock(&pool->lock);
        return false;
    }

    pool->producers++;
    netdata_mutex_unlock(&pool->lock);
    return true;
}

void cmd_pool_producer_leave(CmdPool *pool)
{
    netdata_mutex_lock(&pool->lock);
    cmd_pool_producer_left___while_locked(pool);
    netdata_mutex_unlock(&pool->lock);
}

bool push_cmd(CmdPool *pool, const cmd_data_t *cmd, bool wait_on_full)
{
    netdata_mutex_lock(&pool->lock);

    // counted for the whole call, so close_cmd_pool() cannot return - and the owner cannot go on to
    // release the pool - while this producer is still inside, including while it is parked below
    pool->producers++;

    while (!pool->closed && pool->count == pool->size) {
        if (wait_on_full)
            netdata_cond_wait(&pool->not_full, &pool->lock);
        else {
            cmd_pool_producer_left___while_locked(pool);
            netdata_mutex_unlock(&pool->lock); // No space, return
            return false;
        }
    }

    // Checked under the same lock as the insertion below, so a consumer that closes the pool and a
    // producer that pushes cannot both believe they won: the command is either queued before the
    // close, and the consumer drains it, or refused here and the caller knows not to wait for it.
    if (pool->closed) {
        cmd_pool_producer_left___while_locked(pool);
        netdata_mutex_unlock(&pool->lock);
        return false;
    }

    pool->buffer[pool->tail] = *cmd;
    pool->tail = (pool->tail + 1) % pool->size;
    pool->count++;

    cmd_pool_producer_left___while_locked(pool);
    netdata_mutex_unlock(&pool->lock);
    return true;
}

bool pop_cmd(CmdPool *pool, cmd_data_t *out_cmd) {
    netdata_mutex_lock(&pool->lock);
    if (pool->count == 0) {
        netdata_mutex_unlock(&pool->lock); // No commands to pop
        return false;
    }
    *out_cmd = pool->buffer[pool->head];
    pool->head = (pool->head + 1) % pool->size;
    pool->count--;

    netdata_cond_signal(&pool->not_full);
    netdata_mutex_unlock(&pool->lock);
    return true;
}

void close_cmd_pool(CmdPool *pool) {
    netdata_mutex_lock(&pool->lock);
    pool->closed = true;

    // wake every producer parked on a full pool so it re-checks and gives up
    netdata_cond_broadcast(&pool->not_full);

    // Then wait for them to actually leave. Waking a producer is not the same as it being gone: it
    // still has to reacquire this mutex and return through it. release_cmd_pool() destroys the mutex
    // and the conditions, so returning from here while one is mid-wakeup would destroy the very
    // objects it is about to touch. After this loop the pool is closed for good and empty of
    // producers, so no later push can arrive either.
    while (pool->producers > 0)
        netdata_cond_wait(&pool->no_producers, &pool->lock);

    netdata_mutex_unlock(&pool->lock);
}

void destroy_cmd_pool(CmdPool *pool) {
    netdata_mutex_destroy(&pool->lock);
    netdata_cond_destroy(&pool->not_full);
    netdata_cond_destroy(&pool->no_producers);
}

void release_cmd_pool(CmdPool *pool) {
    netdata_mutex_lock(&pool->lock);

    // Close before freeing, under the lock, even if the owner already called close_cmd_pool().
    // This is what makes the buffer free safe: a producer that passed its owner's own "are we still
    // running" check and was then descheduled arrives here afterwards, and it MUST find the pool
    // refusing rather than a NULL buffer to write into. Owners that never call close_cmd_pool() at
    // all (the metadata sync loop) depend entirely on this.
    pool->closed = true;
    netdata_cond_broadcast(&pool->not_full);

    if (pool->buffer) {
        free(pool->buffer);
        pool->buffer = NULL;
    }

    // pop_cmd() indexes the buffer whenever count is non-zero, so the count has to go with it
    pool->count = 0;
    pool->head = 0;
    pool->tail = 0;

    netdata_mutex_unlock(&pool->lock);

    // The lock and the conditions are deliberately NOT destroyed.
    //
    // close_cmd_pool() can account for producers that are inside the pool, but not for one that has
    // decided to push and is still blocked acquiring pool->lock: it is not counted yet, so the close
    // sees zero producers and returns, and destroying the mutex here would pull it out from under a
    // thread that is about to lock it. Counting cannot fix that - taking the count needs the lock.
    //
    // Not destroying them costs nothing: both pools live inside process-lifetime statics
    // (aclk_sync_config, meta_config), so these are embedded objects, not allocations. Keeping them
    // valid is what lets the late producer above lock, see `closed`, and be turned away safely.
    //
    // A caller that CAN prove no producer remains - one that joined every producer thread - may
    // follow this with destroy_cmd_pool(). Without that, the pool is not reusable: re-initializing
    // one at the same address leaves the previous lock and conditions undestroyed.
}

/// Test

typedef struct {
    CmdPool *pool;
    int total;
    int failed;
} ThreadArgs;

void push_thread(void *arg) {
    ThreadArgs *args = (ThreadArgs *)arg;
    CmdPool *pool = args->pool;
    for (int i = 0; i < args->total; ++i) {
        cmd_data_t cmd = { 0 };
        snprintf(cmd.data, sizeof(cmd.data), "cmd-%d", i);
        push_cmd(pool, &cmd, true);
    }
    fprintf(stderr, "PUSHED: %d commands\n", args->total);
}

void pop_thread(void *arg) {
    ThreadArgs *args = (ThreadArgs *)arg;
    CmdPool *pool = args->pool;

    cmd_data_t cmd;
    for (int i = 0; i < args->total; ) {
        bool got = pop_cmd(pool, &cmd);
        if (got) {
            char expected[64];
            snprintf(expected, sizeof(expected), "cmd-%d", i);
            if (strcmp(cmd.data, expected) != 0) {
                fprintf(stderr, "POPPED: %s --- EXPECTED %s FAILED\n", cmd.data, expected);
                args->failed++;
            }
            i++;
        } else {
            uv_sleep(1);  // avoid busy spin
        }
    }
    fprintf(stderr, "POPPED: %d commands\n", args->total);
}

int test_cmd_pool_fifo()
{
    CmdPool pool;

    int pool_sizes[] = {32, 64, 128, 256};

    for (size_t i = 0; i < sizeof(pool_sizes) / sizeof(pool_sizes[0]); ++i) {
        int pool_size = pool_sizes[i];
        init_cmd_pool(&pool, pool_size);

        ThreadArgs args = {.pool = &pool, .total = 1000, .failed = 0};
        uv_thread_t producer, consumer;
        fprintf(stderr, "Testing pool size %d\n", pool_size);

        uv_thread_create(&producer, push_thread, &args);
        uv_thread_create(&consumer, pop_thread, &args);

        uv_thread_join(&producer);
        uv_thread_join(&consumer);

        release_cmd_pool(&pool);
        // both threads are joined above, so nothing can still reach the pool: this is the one
        // caller that may destroy the synchronization objects, and it MUST, because the next
        // iteration initializes a pool at this same address
        destroy_cmd_pool(&pool);

        if (args.failed) {
            fprintf(stderr, "Multithreaded FIFO test failed with %d errors.\n", args.failed);
            return 1;
        }
    }
    fprintf(stderr, "Multithreaded FIFO test passed.\n");
    return 0;
}
