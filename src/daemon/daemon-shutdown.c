// SPDX-License-Identifier: GPL-3.0-or-later

#include "daemon-shutdown.h"
#include "daemon-service.h"
#include "status-file.h"
#include "daemon/daemon-shutdown-watcher.h"
#include "static_threads.h"
#include "common.h"
#include "web/api/queries/weights.h"

#include <curl/curl.h>

#ifdef ENABLE_SENTRY
#include "sentry-native/sentry-native.h"
#endif

// External configuration structures that need cleanup
extern struct config netdata_config;
extern struct config cloud_config;

// Functions to free various configurations
void claim_config_free(void);
void cgroup_netdev_link_destroy(void);
void bearer_tokens_destroy(void);
void alerts_by_x_cleanup(void);
void websocket_threads_join(void);
void mcp_functions_registry_cleanup(void);

static bool abort_on_fatal = true;

void abort_on_fatal_disable(void) {
    abort_on_fatal = false;
}

void abort_on_fatal_enable(void) {
    abort_on_fatal = true;
}

#ifdef ENABLE_SENTRY
NEVER_INLINE
static bool shutdown_on_fatal(void) {
    // keep this as a separate function, to have it logged like this in sentry
    if(abort_on_fatal)
        abort();
    else
        return false;
}
#endif

void web_client_cache_destroy(void);

extern struct netdata_static_thread *static_threads;

void netdata_log_exit_reason(void) {
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    EXIT_REASON_2buffer(wb, exit_initiated_get(), ", ");

    ND_LOG_STACK lgs[] = {
        ND_LOG_FIELD_UUID(NDF_MESSAGE_ID, &netdata_exit_msgid),
        ND_LOG_FIELD_END(),
    };
    ND_LOG_STACK_PUSH(lgs);

    nd_log(NDLS_DAEMON, is_exit_reason_normal(exit_initiated_get()) ? NDLP_NOTICE : NDLP_CRIT,
           "NETDATA SHUTDOWN: initializing shutdown with code due to: %s",
           buffer_tostring(wb));
}

void cancel_main_threads(void) {
    nd_log_limits_unlimited();

    if (!static_threads)
        return;

    int i;
    for (i = 0; static_threads[i].name != NULL ; i++) {
        if (static_threads[i].enabled == NETDATA_MAIN_THREAD_RUNNING) {
            if (static_threads[i].thread) {
                netdata_log_info("EXIT: Stopping main thread: %s", static_threads[i].name);
                nd_thread_signal_cancel(static_threads[i].thread);
            } else {
                netdata_log_info("EXIT: No thread running (marking as EXITED): %s", static_threads[i].name);
                static_threads[i].enabled = NETDATA_MAIN_THREAD_EXITED;
            }
        }
    }

    for (i = 0; static_threads[i].name != NULL ; i++) {
        if(static_threads[i].thread && !nd_thread_is_me(static_threads[i].thread)) {
            if (static_threads[i].enabled == NETDATA_MAIN_THREAD_EXITED)
                nd_thread_join(static_threads[i].thread);
        }
    }
    netdata_log_info("All threads finished.");

    // Static threads receive pointers into this array and may still run cleanup
    // handlers after cancellation. Keep it alive until process exit.
}

#ifdef ENABLE_DBENGINE
static void rrdeng_exit_background(void *ptr) {
    struct rrdengine_instance *ctx = ptr;
    rrdeng_exit(ctx);
}

static void rrdeng_quiesce_all()
{
    for (size_t tier = 0; tier < nd_profile.storage_tiers; tier++)
        rrdeng_quiesce(multidb_ctx[tier]);
}

static void rrdeng_flush_everything_and_wait(bool wait_flush, bool wait_collectors, bool dirty_only) {
    static size_t starting_size_to_flush = 0;

    if(!pgc_hot_and_dirty_entries(main_cache))
        return;

    nd_log(NDLS_DAEMON, NDLP_INFO, "Flushing DBENGINE %s dirty pages...", dirty_only ? "only" : "hot &");
    for (size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
        if (dirty_only)
            rrdeng_flush_dirty(multidb_ctx[tier]);
        else
            rrdeng_flush_all(multidb_ctx[tier]);
    }

    struct pgc_statistics pgc_main_stats = pgc_get_statistics(main_cache);
    size_t size_to_flush = pgc_main_stats.queues[PGC_QUEUE_HOT].size + pgc_main_stats.queues[PGC_QUEUE_DIRTY].size;
    size_t entries_to_flush = pgc_main_stats.queues[PGC_QUEUE_HOT].entries + pgc_main_stats.queues[PGC_QUEUE_DIRTY].entries;
    if(size_to_flush > starting_size_to_flush || !starting_size_to_flush)
        starting_size_to_flush = size_to_flush;

    if(wait_collectors) {
        size_t running = 1;
        size_t count = 50;
        while (running && count) {
            running = 0;
            for (size_t tier = 0; tier < nd_profile.storage_tiers; tier++)
                running += rrdeng_collectors_running(multidb_ctx[tier]);

            if (running) {
                nd_log_limit_static_thread_var(erl, 1, 100 * USEC_PER_MS);
                nd_log_limit(&erl, NDLS_DAEMON, NDLP_NOTICE, "waiting for %zu collectors to finish", running);
            }
            count--;
        }
    }

    if(!wait_flush)
        return;

    for(size_t iterations = 0; true ;iterations++) {
        pgc_main_stats = pgc_get_statistics(main_cache);
        size_to_flush = pgc_main_stats.queues[PGC_QUEUE_HOT].size + pgc_main_stats.queues[PGC_QUEUE_DIRTY].size;
        entries_to_flush = pgc_main_stats.queues[PGC_QUEUE_HOT].entries + pgc_main_stats.queues[PGC_QUEUE_DIRTY].entries;
        if(!starting_size_to_flush || size_to_flush > starting_size_to_flush)
            starting_size_to_flush = size_to_flush;

        if(!size_to_flush || !entries_to_flush)
            break;

        size_t flushed = starting_size_to_flush - size_to_flush;

        if(iterations % 10 == 0) {
            char hot[64], dirty[64];
            size_snprintf(hot, sizeof(hot), pgc_main_stats.queues[PGC_QUEUE_HOT].size, "B", false);
            size_snprintf(dirty, sizeof(hot), pgc_main_stats.queues[PGC_QUEUE_DIRTY].size, "B", false);

            nd_log(NDLS_DAEMON, NDLP_INFO, "DBENGINE: flushing at %.2f%% { hot: %s, dirty: %s }...",
                   (double)flushed * 100.0 / (double)starting_size_to_flush,
                   hot, dirty);
        }
        sleep_usec(100 * USEC_PER_MS);
    }
    nd_log(NDLS_DAEMON, NDLP_INFO, "DBENGINE: flushing completed!");
}
#endif

// set when shutdown stopped waiting for dbengine or parallel weights work that may still be running
static bool work_abandoned = false;

// The last thing shutdown does. When shutdown gave up on work that may still be running (a SQLite user on a libuv
// threadpool worker, see sqlite_teardown_is_unsafe(), undrained dbengine work, or a parallel weights chunk),
// exit() would run destructors under it: libuv's library destructor joins every threadpool thread - so the process
// would wait for the job it already gave up on, until systemd kills it - and the other destructors free state that
// work may still use. Shutdown is complete and its status saved by then: leave without running destructors. No
// stdio flush either: a thread stuck mid-write may hold a stdio lock (the logger uses raw write()).
// The SQLite latch is also set when no time was left to close the databases; this is harmless then.
NORETURN void netdata_exit_process(int status) {
    if(sqlite_teardown_is_unsafe() || __atomic_load_n(&work_abandoned, __ATOMIC_RELAXED))
        _exit(status);

    exit(status);
}

static void netdata_cleanup_and_exit(EXIT_REASON reason, bool abnormal, bool exit_when_done) {
    exit_initiated_set(reason);

    // false when dbengine work may still be running after its event loop stopped
    bool dbengine_drained __maybe_unused = true;
    bool weights_drained __maybe_unused = true;

    // don't recurse (due to a fatal, while exiting)
    static bool run = false;
    if(run) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "EXIT: Recursion detected. Exiting immediately.");
        // the first shutdown may be in the middle of a bounded wait, before it latched anything it gave up on:
        // never run destructors here (libuv's would join threadpool workers that may still be running)
        _exit(1);
    }
    run = true;
    daemon_status_file_update_status(DAEMON_STATUS_EXITING);
    nd_log_limits_unlimited();
    netdata_log_exit_reason();

    watcher_thread_start();
    watcher_shutdown_begin();

#ifdef ENABLE_DBENGINE
    if(!abnormal && dbengine_enabled) {
        rrdeng_quiesce_all();
        rrdeng_flush_everything_and_wait(false, false, true);
    }
#endif

    // Stop metadata detection before its publication targets start shutting down.
    service_wait_exit(SERVICE_SYSTEM_INFO, 5 * USEC_PER_SEC);
    service_signal_exit(ABILITY_WEB_REQUESTS | SERVICE_ACLK | ABILITY_STREAMING_CONNECTIONS | SERVICE_SYSTEMD);

    service_signal_exit(SERVICE_EXPORTERS | SERVICE_HEALTH | SERVICE_WEB_SERVER | SERVICE_HTTPD);

    watcher_step_complete(WATCHER_STEP_ID_DISABLE_MAINTENANCE_NEW_QUERIES_NEW_WEB_REQUESTS_NEW_STREAMING_CONNECTIONS);

    service_wait_exit(SERVICE_SYSTEMD, 5 * USEC_PER_SEC);
    watcher_step_complete(WATCHER_STEP_ID_STOP_MAINTENANCE_THREAD);

    service_wait_exit(SERVICE_EXPORTERS | SERVICE_HEALTH | SERVICE_WEB_SERVER | SERVICE_HTTPD, 3 * USEC_PER_SEC);
    watcher_step_complete(WATCHER_STEP_ID_STOP_EXPORTERS_HEALTH_AND_WEB_SERVERS_THREADS);

    // Drain websocket threads while data substrates are still alive. Websocket
    // message dispatch (e.g. MCP) is synchronous on the websocket thread; an
    // in-flight handler will not let the loop observe its cancel flag until it
    // returns. If we wait until after dbengine/metasync/workers are gone, an
    // MCP request that needs them never returns and the watchdog aborts.
    websocket_threads_join();
    watcher_step_complete(WATCHER_STEP_ID_STOP_WEBSOCKET_THREADS);

    stream_threads_cancel();
    service_wait_exit(SERVICE_COLLECTORS | SERVICE_STREAMING, 20 * USEC_PER_SEC);
    service_signal_exit(SERVICE_STREAMING_CONNECTOR);
    watcher_step_complete(WATCHER_STEP_ID_STOP_COLLECTORS_AND_STREAMING_THREADS);

#ifdef ENABLE_DBENGINE
    if(!abnormal && dbengine_enabled) {
        // flush all dirty pages now that all collectors and streaming completed
        rrdeng_flush_everything_and_wait(false, false, true);
    }
#endif

    service_wait_exit(SERVICE_REPLICATION, 5 * USEC_PER_SEC);
    watcher_step_complete(WATCHER_STEP_ID_STOP_REPLICATION_THREADS);

    ml_stop_threads();
    // ml_stop_threads() only stops and joins the ML threads. It deliberately does
    // NOT free the training queue: the collector stop above is bounded to 20s,
    // so a slow collector can still reach ml_queue_push() from here on. The free
    // happens in ml_workers_free(), from the FSANITIZE_ADDRESS block below.
    //
    // ml_fini() (which closes ml_db) is deferred until after
    // metadata_sync_shutdown() drains the metasync workers below. Those
    // workers call ml_dimension_load_models() which uses ml_db; closing it
    // here exposes the metasync worker to a use-after-free on the SQLite
    // handle and triggers SIGSEGV inside sqlite3_prepare_v2 -> findElementWithHash.
    watcher_step_complete(WATCHER_STEP_ID_DISABLE_ML_DETEC_AND_TRAIN_THREADS);

    service_wait_exit(SERVICE_CONTEXT, 5 * USEC_PER_SEC);
    watcher_step_complete(WATCHER_STEP_ID_STOP_CONTEXT_THREAD);

    web_client_cache_destroy();
    watcher_step_complete(WATCHER_STEP_ID_CLEAR_WEB_CLIENT_CACHE);

    aclk_synchronization_shutdown();
    watcher_step_complete(WATCHER_STEP_ID_STOP_ACLK_SYNC_THREAD);

    service_signal_exit(SERVICE_ACLK);

    service_wait_exit(SERVICE_ACLK, 3 * USEC_PER_SEC);
    watcher_step_complete(WATCHER_STEP_ID_STOP_ACLK_MQTT_THREAD);

    service_wait_exit(~0, 20 * USEC_PER_SEC);

    // after every service that can issue a weights request (web, websockets/MCP, ACLK) has stopped,
    // and before dbengine stops: accepted chunks finish, later requests run their chunks inline.
    // Not waited for on an abnormal exit, like the dbengine drain: the fatal may be on a WEIGHTS thread (which
    // would wait for itself) or hold the weights lock. Chunks may then still be running: skip the ASAN teardown.
    if(abnormal)
        weights_drained = false;
    else if(!weights_parallel_shutdown()) {
        weights_drained = false;
        __atomic_store_n(&work_abandoned, true, __ATOMIC_RELAXED);
        daemon_status_file_shutdown_gave_up("WEIGHTS ", "parallel weights work may still be running");
    }
    watcher_step_complete(WATCHER_STEP_ID_STOP_ALL_REMAINING_WORKER_THREADS);

    cancel_main_threads();

    // Stop the netdatacli command loop. Its handlers use db_meta directly, and commands_exit()
    // is otherwise reached only from the signal path - on every other exit path the command
    // thread just keeps running, straight through the SQLite teardown below.
    //
    // Drain it HERE, alongside the other thread cancellations, rather than just before the
    // SQLite teardown. By that later point rrdhosts, dbengine and the metadata loop are already
    // gone, so waiting there for a handler like remove-stale-node would be waiting for it to
    // finish operating on subsystems that no longer exist. Draining here also matches what the
    // signal path already does, so the two orders agree.
    //
    // commands_exit() is idempotent and re-entry safe; where it cannot drain (it is called from
    // the command thread itself, or another thread is already draining) it marks the SQLite
    // teardown unsafe instead, which is the other half of the same contract.
    //
    // Skipped entirely on an abnormal exit: there the teardown is suppressed anyway (see the
    // abnormal latch below), so the join would buy nothing - while a handler blocked on a lock
    // held by the thread that is currently fatal()ing would turn that fatal into a 135 s
    // watchdog SIGABRT, destroying the evidence of what actually went wrong.
    if (!abnormal)
        commands_exit();

    // Billed to CANCEL_MAIN_THREADS deliberately: commands_exit() joins the command loop, so its
    // duration belongs to a thread-stopping step. Completing the step before it would charge the
    // join to whatever step ran next, which did nothing - and this join is the one thing here
    // that can plausibly stall a shutdown, so it must not be misattributed in the timings the
    // status file records.
    watcher_step_complete(WATCHER_STEP_ID_CANCEL_MAIN_THREADS);

    if (abnormal) {
        watcher_step_complete(WATCHER_STEP_ID_STOP_COLLECTION_FOR_ALL_HOSTS);
        watcher_step_complete(WATCHER_STEP_ID_WAIT_FOR_DBENGINE_COLLECTORS_TO_FINISH);
        watcher_step_complete(WATCHER_STEP_ID_STOP_DBENGINE_TIERS);
        watcher_step_complete(WATCHER_STEP_ID_STOP_METASYNC_THREADS);
    }
    else
    {
        // exit cleanly
        rrd_finalize_collection_for_all_hosts();
        watcher_step_complete(WATCHER_STEP_ID_STOP_COLLECTION_FOR_ALL_HOSTS);

#ifdef ENABLE_DBENGINE
        if(dbengine_enabled) {
            // flush anything remaining and wait for collectors to finish
            rrdeng_flush_everything_and_wait(true, true, false);
            watcher_step_complete(WATCHER_STEP_ID_WAIT_FOR_DBENGINE_COLLECTORS_TO_FINISH);

            ND_THREAD **th = callocz(nd_profile.storage_tiers, sizeof(*th));
            for (size_t tier = 0; tier < nd_profile.storage_tiers; tier++)
                th[tier] = nd_thread_create("rrdeng-exit", NETDATA_THREAD_OPTION_DEFAULT, rrdeng_exit_background, multidb_ctx[tier]);

            // flush anything remaining again - just in case
            rrdeng_flush_everything_and_wait(true, true, false);

            for (size_t tier = 0; tier < nd_profile.storage_tiers; tier++)
                nd_thread_join(th[tier]);

            freez(th);

            dbengine_drained = dbengine_shutdown();
            if(!dbengine_drained) {
                __atomic_store_n(&work_abandoned, true, __ATOMIC_RELAXED);
                daemon_status_file_shutdown_gave_up("DBENGINE ", "pool work may still be running");
            }
            watcher_step_complete(WATCHER_STEP_ID_STOP_DBENGINE_TIERS);
        }
        else {
            // Skip these steps
            watcher_step_complete(WATCHER_STEP_ID_WAIT_FOR_DBENGINE_COLLECTORS_TO_FINISH);
            watcher_step_complete(WATCHER_STEP_ID_STOP_DBENGINE_TIERS);
        }
#else
        // Skip these steps
        watcher_step_complete(WATCHER_STEP_ID_WAIT_FOR_DBENGINE_COLLECTORS_TO_FINISH);
        watcher_step_complete(WATCHER_STEP_ID_STOP_DBENGINE_TIERS);
#endif

        metadata_sync_shutdown();
        ml_fini();
        watcher_step_complete(WATCHER_STEP_ID_STOP_METASYNC_THREADS);
    }

    // Do not record the shutdown duration in SQLite here. The steps above may have given up on threads (the
    // metadata worker, health) that are still inside db_meta, and any statement on that shared connection would
    // wait for them until the shutdown watchdog aborts the agent. The watcher records the duration in the status
    // file instead, and the next start imports it into the agent event log.

    nd_thread_join_threads();
    watcher_step_complete(WATCHER_STEP_ID_JOIN_STATIC_THREADS);

    // Everything below destroys SQLite state. Before any of it, establish that nobody can
    // still be using it - and where we cannot establish that, say so and let the teardown
    // suppress itself rather than free memory out from under a running thread.
    //
    // HEALTH is the thread that matters here. It caches prepared statements (the
    // SQLITE_ACQUIRE_STATEMENT(is_health_thread, ...) sites in sqlite_health.c /
    // sqlite_aclk_alert.c) and nothing above
    // joins it: service_wait_exit() at the top of this function is bounded and proceeds
    // regardless, and nd_thread_join_threads() only drains threads that have ALREADY exited.
    // Ask the service registry directly - a thread leaves it from its per-thread cleanup,
    // which runs after its own cleanup handlers, so "gone" means health finished finalizing
    // its statements.
    //
    // Do NOT try to infer this from the service_wait_exit() call above: it was given a mask of
    // four services and returns a single bool for all of them, so a slow HTTPD would look
    // exactly like a live HEALTH and we would suppress teardown on every ordinary shutdown.
    if (service_is_running(SERVICE_HEALTH))
        sqlite_mark_teardown_unsafe(
            "the health thread is still running and may be using its cached SQL statements");

    // An abnormal exit skipped the whole block above: metadata_sync_shutdown() and ml_fini()
    // never ran, so the metadata thread and its libuv workers were never asked to stop and are
    // still binding and stepping statements against db_meta, db_context_meta and - through
    // metadata_scan_host() -> ml_dimension_load_models() - ml_db. None of the latch setters in
    // those functions can have fired, because neither function was called.
    //
    // Zombie detection alone does not cover this: it samples sqlite3_next_stmt() at one instant,
    // so a worker that is between statements, about to call sqlite3_prepare_v2(), leaves nothing
    // attached and the teardown would proceed underneath it.
    //
    // This is also the path where tearing SQLite down does the most damage: a second crash
    // inside the teardown masks the fatal that caused the abnormal exit in the first place,
    // which is exactly the evidence we need to diagnose it.
    if (abnormal)
        sqlite_mark_teardown_unsafe(
            "the shutdown is abnormal, so the metadata and ML subsystems were never stopped");

    sqlite_close_databases();
    sqlite_library_shutdown();
    watcher_step_complete(WATCHER_STEP_ID_CLOSE_SQL_DATABASES);

    // unlink the pid
    if(pidfile && *pidfile && unlink(pidfile) != 0)
        netdata_log_error("EXIT: cannot unlink pidfile '%s'.", pidfile);

    // unlink the pipe
    // During the commands_exit() signal-handler path, libuv may already
    // have unlinked the pipe on close. For other exit paths the command
    // thread keeps running and we must clean it up here. ENOENT just means
    // libuv beat us to removing it.
    // On Windows, the pipe is a Named Pipe (\\.\pipe\...) — a kernel object,
    // not a filesystem path. Windows cleans it up automatically when the last
    // handle closes; unlink()/DeleteFile() on a pipe path always fails.
#if !defined(OS_WINDOWS)
    // commands_exit() above (or the earlier signal-handler call) has normally stopped the
    // command loop by now, and libuv unlinks the pipe when it closes. Two exceptions, where the
    // loop is still live and we unlink from under it:
    //
    //  - `netdatacli shutdown-agent`: shutdown runs ON the command event-loop thread, so it
    //    cannot be joined. The SQLite teardown is NOT suppressed here, and does not need to be:
    //    CMD_EXIT runs inline in parse_commands() and touches no SQLite, and that thread is
    //    executing the teardown rather than serving the loop. It is suppressed only if some
    //    OTHER command is in flight at the time.
    //  - an abnormal exit, where commands_exit() is skipped entirely. The teardown IS suppressed
    //    there, by the abnormal latch above.
    //
    // ENOENT just means libuv beat us to it.
    const char *pipe = daemon_pipename();
    if(pipe && *pipe && unlink(pipe) != 0 && errno != ENOENT)
        netdata_log_error("EXIT: cannot unlink netdatacli socket file '%s'.", pipe);
#endif

    watcher_step_complete(WATCHER_STEP_ID_REMOVE_PID_FILE);

    netdata_ssl_cleanup();
    watcher_step_complete(WATCHER_STEP_ID_FREE_OPENSSL_STRUCTURES);

    // last: everything after this (the final status save, the out-of-memory fatal) reads the retained sample.
    // A sampler stuck in a system memory read (e.g. a hung lxcfs) is left behind.
    bool sysmem_sampler_stopped = os_system_memory_sampler_stop(5 * USEC_PER_SEC);
    if(!sysmem_sampler_stopped) {
        __atomic_store_n(&work_abandoned, true, __ATOMIC_RELAXED);
        daemon_status_file_shutdown_gave_up("SYSMEM ", "SYSMEM could not be stopped (may be stuck reading system memory)");
    }
    watcher_step_complete(WATCHER_STEP_ID_STOP_SYSTEM_MEMORY_SAMPLER);

    watcher_shutdown_end();
    watcher_thread_stop();

#if defined(FSANITIZE_ADDRESS)
    // a worker still running would use what the teardown frees. Health waits for notifications
    // without the alert dictionary lock, and rrdhost_free_all() does not take the host pin health
    // holds, so a health thread that has not exited yet can still be using a host.
    if(!dbengine_drained || !weights_drained || !sysmem_sampler_stopped || service_is_running(SERVICE_HEALTH))
        fprintf(stderr, "\nWARNING: dbengine, weights, health or the system memory sampler may still be running, skipping the teardown.\n");
    else {
        fprintf(stderr, "\n");

        fprintf(stderr, "Stopping spawn server...\n");
        netdata_main_spawn_server_cleanup();

        fprintf(stderr, "Freeing all RRDHOSTs...\n");
        mcp_functions_registry_cleanup();
        rrdhost_free_all();
        dyncfg_shutdown();
        nrpc_inflight_calls_destroy();
        nrpc_registries_destroy();
        health_plugin_destroy();
        cgroup_netdev_link_destroy();
        bearer_tokens_destroy();

        // Deferred from ml_stop_threads(): the ML training queue must outlive every
        // collector that can reach ml_queue_push(), and the collector stop above is
        // time-bounded. Safe here, after rrdhost_free_all() removed all producers.
        ml_workers_free();

        fprintf(stderr, "Cleaning up destroyed dictionaries...\n");
        size_t dictionaries_referenced = cleanup_destroyed_dictionaries(true);
        if(dictionaries_referenced)
            fprintf(stderr, "WARNING: There are %zu dictionaries with references in them, that cannot be destroyed.\n",
                    dictionaries_referenced);
                
        // Always report dictionary allocations during ASAN builds
        dictionary_print_still_allocated_stacktraces();

    #ifdef ENABLE_DBENGINE
        // destroy the caches in reverse order (extent and open depend on main cache)
        fprintf(stderr, "Destroying extent cache (PGC)...\n");
        pgc_destroy(extent_cache, false);
        fprintf(stderr, "Destroying open cache (PGC)...\n");
        pgc_destroy(open_cache, false);
        fprintf(stderr, "Destroying main cache (PGC)...\n");
        pgc_destroy(main_cache, false);

        fprintf(stderr, "Destroying metrics registry (MRG)...\n");
        size_t metrics_referenced = mrg_destroy(main_mrg);
        if(metrics_referenced)
            fprintf(stderr, "WARNING: MRG had %zu metrics referenced.\n",
                metrics_referenced);

        for(size_t tier = 0; tier < nd_profile.storage_tiers; tier++) {
            if(multidb_ctx[tier]) {
                fprintf(stderr, "Finalizing data files for tier %zu...\n", tier);
                finalize_rrd_files(multidb_ctx[tier]);
                memset(multidb_ctx[tier], 0, sizeof(*multidb_ctx[tier]));
            }
        }
    #endif

        fprintf(stderr, "Destroying UUIDMap...\n");
        size_t uuid_referenced = uuidmap_destroy();
        if(uuid_referenced)
            fprintf(stderr, "WARNING: UUIDMAP had %zu UUIDs referenced.\n",
                uuid_referenced);

        fprintf(stderr, "Freeing configuration resources...\n");
        claim_config_free();
        exporting_config_free();
        stream_config_free();
        inicfg_free(&cloud_config);
        inicfg_free(&netdata_config);

        fprintf(stderr, "Cleaning up worker utilization...\n");
        worker_utilization_cleanup();

        alerts_by_x_cleanup();
        size_t strings_referenced = string_destroy();
        if(strings_referenced)
            fprintf(stderr, "WARNING: STRING has %zu strings still allocated.\n",
                    strings_referenced);

        rrdlabels_aral_destroy(true);
        fprintf(stderr, "RRDLABELS remaining in registry: %d.\n", rrdlabels_registry_count());

        fprintf(stderr, "All done, exiting...\n");
    }
#endif

#if defined(OS_WINDOWS)
    if (!abnormal)
        nd_log_stop_windows_async();
#endif
    if(!exit_when_done) {
        curl_global_cleanup();
        return;
    }

#ifdef ENABLE_SENTRY
    if(abnormal)
        shutdown_on_fatal();

    nd_sentry_fini();
    curl_global_cleanup();
#if defined(OS_WINDOWS)
    if (!abnormal)
        nd_windows_signal_shutdown_complete();
#endif
    netdata_exit_process(abnormal ? 1 : 0);
#else
    if(abnormal)
        _exit(1);
    else {
        curl_global_cleanup();
#if defined(OS_WINDOWS)
        nd_windows_signal_shutdown_complete();
#endif
        netdata_exit_process(0);
    }
#endif
}

void netdata_exit_gracefully(EXIT_REASON reason, bool exit_when_done) {
    exit_initiated_add(reason);
    FUNCTION_RUN_ONCE();
    netdata_cleanup_and_exit(reason, false, exit_when_done);
}

// the final callback for the fatal() function
void netdata_exit_fatal(void) {
    netdata_cleanup_and_exit(EXIT_REASON_FATAL, true, true);
    exit(1);
}
