// SPDX-License-Identifier: GPL-3.0-or-later

#include "common.h"
#include "status-file.h"
#include "buildinfo.h"

#include <curl/curl.h>
#include <openssl/evp.h>
#include <openssl/pem.h>
#include <openssl/err.h>
#include "status-file-dmi.h"
#include "status-file-product.h"

#ifdef ENABLE_SENTRY
#include "sentry-native/sentry-native.h"
#endif

#include "status-file-dedup.h"
#include "status-file-io.h"

#define STATUS_FILENAME "status-netdata.json"

// Shutdown progress records (the step netdata is in), saved without fsync so a slow disk does not delay the shutdown.
// They live in their own file, so a power loss that empties it cannot touch the synced record in STATUS_FILENAME.
#define STATUS_PROGRESS_FILENAME "status-netdata-progress.json"

ENUM_STR_MAP_DEFINE(DAEMON_STATUS) = {
    { DAEMON_STATUS_NONE, "none"},
    { DAEMON_STATUS_INITIALIZING, "initializing"},
    { DAEMON_STATUS_RUNNING, "running"},
    { DAEMON_STATUS_EXITING, "exiting"},
    { DAEMON_STATUS_EXITED, "exited"},

    // terminator
    { 0, NULL },
};
ENUM_STR_DEFINE_FUNCTIONS(DAEMON_STATUS, DAEMON_STATUS_NONE, "none");

ENUM_STR_MAP_DEFINE(DAEMON_OS_TYPE) = {
    {DAEMON_OS_TYPE_UNKNOWN, "unknown"},
    {DAEMON_OS_TYPE_LINUX, "linux"},
    {DAEMON_OS_TYPE_FREEBSD, "freebsd"},
    {DAEMON_OS_TYPE_MACOS, "macos"},
    {DAEMON_OS_TYPE_WINDOWS, "windows"},

    // terminator
    { 0, NULL },
};
ENUM_STR_DEFINE_FUNCTIONS(DAEMON_OS_TYPE, DAEMON_OS_TYPE_UNKNOWN, "unknown");

static DAEMON_STATUS_FILE last_session_status = {
    .v = 0,
    .fatal = {
        .spinlock = SPINLOCK_INITIALIZER,
    },
};

static DAEMON_STATUS_FILE session_status = {
    .v = STATUS_FILE_VERSION,
    .fatal = {
        .spinlock = SPINLOCK_INITIALIZER,
    },
};

static bool status_threshold_trigger_smaller(bool *last, double threshold, double hysteresis, double free_mem) {
    bool triggered = *last;
    if (free_mem < threshold)
        *last = true;
    if (free_mem >= threshold + hysteresis)
        *last = false;
    return !triggered && *last;
}

void daemon_status_file_periodic_update(void) {
    static const usec_t save_every_ut = 15 * 60 * USEC_PER_SEC;
    static usec_t last_update_mt;
    static bool initialized;
    static bool triggered1, triggered5, triggered10;

    double free_mem = os_system_memory_available_percent(os_system_memory_cached(OS_SYSTEM_MEMORY_MAX_AGE_UT));
    bool save_again =
        status_threshold_trigger_smaller(&triggered1, 1.0, 1.0, free_mem) ||
        status_threshold_trigger_smaller(&triggered5, 5.0, 1.0, free_mem) ||
        status_threshold_trigger_smaller(&triggered10, 10.0, 1.0, free_mem);
    usec_t mt = now_monotonic_usec();

    if (!initialized) {
        last_update_mt = mt;
        initialized = true;
    }

    if ((mt - last_update_mt) >= save_every_ut || save_again) {
        daemon_status_file_update_status(DAEMON_STATUS_NONE);
#if defined(OS_WINDOWS)
        last_update_mt = mt;
#else
        last_update_mt += save_every_ut;
#endif
    }
}

// Normal writers publish into the inactive slot until a deadly signal freezes slot reuse.
static DAEMON_STATUS_FILE session_status_for_signals[2] = {
    {
        .v = STATUS_FILE_VERSION,
        .fatal = {
            .spinlock = SPINLOCK_INITIALIZER,
        },
    },
    {
        .v = STATUS_FILE_VERSION,
        .fatal = {
            .spinlock = SPINLOCK_INITIALIZER,
        },
    },
};
#define SIGNAL_SNAPSHOT_SLOT_MASK UINT32_C(1)
#define SIGNAL_SNAPSHOT_FROZEN (UINT32_C(1) << 1)
#define SIGNAL_SNAPSHOT_STATUS_SHIFT 2
static uint32_t session_status_for_signals_state =
    (uint32_t)DAEMON_STATUS_NONE << SIGNAL_SNAPSHOT_STATUS_SHIFT;
static SPINLOCK session_status_for_signals_spinlock = SPINLOCK_INITIALIZER;

// Writers remain concurrent with each other. The high bit only excludes the short snapshot copy.
#define SESSION_STATUS_SNAPSHOT_COPYING (UINT32_C(1) << 31)
static uint32_t session_status_snapshot_source_state = 0;

_Static_assert(__atomic_always_lock_free(sizeof(session_status_for_signals_state),
                                         &session_status_for_signals_state),
               "signal status snapshot state must be lock-free");
_Static_assert(__atomic_always_lock_free(sizeof(session_status_snapshot_source_state),
                                         &session_status_snapshot_source_state),
               "status snapshot source state must be lock-free");
_Static_assert(__atomic_always_lock_free(sizeof(session_status_for_signals[0].v),
                                         &session_status_for_signals[0].v),
               "signal status version state must be lock-free");

static void daemon_status_file_session_status_writer_enter(void) {
    uint32_t state = __atomic_load_n(&session_status_snapshot_source_state, __ATOMIC_ACQUIRE);

    for(;;) {
        if(state & SESSION_STATUS_SNAPSHOT_COPYING) {
            state = __atomic_load_n(&session_status_snapshot_source_state, __ATOMIC_ACQUIRE);
            continue;
        }

        if(__atomic_compare_exchange_n(&session_status_snapshot_source_state, &state, state + 1,
                                       false, __ATOMIC_ACQUIRE, __ATOMIC_RELAXED))
            return;
    }
}

static void daemon_status_file_session_status_writer_leave(void) {
    __atomic_sub_fetch(&session_status_snapshot_source_state, 1, __ATOMIC_RELEASE);
}

static bool daemon_status_file_signal_snapshot_source_acquire(void) {
    uint32_t expected = 0;
    return __atomic_compare_exchange_n(&session_status_snapshot_source_state, &expected,
                                       SESSION_STATUS_SNAPSHOT_COPYING, false,
                                       __ATOMIC_ACQUIRE, __ATOMIC_RELAXED);
}

static void daemon_status_file_signal_snapshot_source_release(void) {
    __atomic_store_n(&session_status_snapshot_source_state, 0, __ATOMIC_RELEASE);
}

_Static_assert(offsetof(DAEMON_STATUS_FILE, fatal.line) ==
                   ((offsetof(DAEMON_STATUS_FILE, fatal.spinlock) + sizeof(SPINLOCK) + _Alignof(long) - 1) /
                    _Alignof(long)) * _Alignof(long),
               "fatal.line must be the first payload field after fatal.spinlock");
_Static_assert(offsetof(DAEMON_STATUS_FILE, fatal) + sizeof(((DAEMON_STATUS_FILE *)0)->fatal) ==
                   sizeof(DAEMON_STATUS_FILE),
               "fatal must remain the last DAEMON_STATUS_FILE member");

static void daemon_status_file_copy_signal_snapshot(DAEMON_STATUS_FILE *dst, const DAEMON_STATUS_FILE *src) {
    const size_t fatal_payload_offset = offsetof(DAEMON_STATUS_FILE, fatal.line);

    // Keep each slot's synchronization object initialized and private to that slot.
    memcpy(dst, src, offsetof(DAEMON_STATUS_FILE, fatal));
    memcpy((char *)dst + fatal_payload_offset, (const char *)src + fatal_payload_offset,
           sizeof(*dst) - fatal_payload_offset);
}

static bool daemon_status_file_signal_snapshots_frozen(void) {
    return (__atomic_load_n(&session_status_for_signals_state, __ATOMIC_ACQUIRE) &
            SIGNAL_SNAPSHOT_FROZEN) != 0;
}

static void daemon_status_file_freeze_signal_snapshots(void) {
    __atomic_fetch_or(&session_status_for_signals_state, SIGNAL_SNAPSHOT_FROZEN, __ATOMIC_ACQ_REL);
}

static void daemon_status_file_publish_session_status_for_signals(void) {
    if(daemon_status_file_signal_snapshots_frozen())
        return;

    spinlock_lock(&session_status_for_signals_spinlock);

    uint32_t current_state = __atomic_load_n(&session_status_for_signals_state, __ATOMIC_ACQUIRE);
    if(!(current_state & SIGNAL_SNAPSHOT_FROZEN) && daemon_status_file_signal_snapshot_source_acquire()) {
        uint32_t next_slot = (current_state & SIGNAL_SNAPSHOT_SLOT_MASK) ^ SIGNAL_SNAPSHOT_SLOT_MASK;
        DAEMON_STATUS_FILE *next = &session_status_for_signals[next_slot];

        daemon_status_file_copy_signal_snapshot(next, &session_status);

        uint32_t next_state = ((uint32_t)next->status << SIGNAL_SNAPSHOT_STATUS_SHIFT) | next_slot;
        // A concurrent freeze wins this CAS and keeps the previously active slot immutable.
        __atomic_compare_exchange_n(&session_status_for_signals_state, &current_state, next_state,
                                    false, __ATOMIC_RELEASE, __ATOMIC_RELAXED);
        daemon_status_file_signal_snapshot_source_release();
    }

    spinlock_unlock(&session_status_for_signals_spinlock);
}

static DAEMON_STATUS_FILE *daemon_status_file_signal_status(void) {
    uint32_t state = __atomic_load_n(&session_status_for_signals_state, __ATOMIC_ACQUIRE);
    return &session_status_for_signals[state & SIGNAL_SNAPSHOT_SLOT_MASK];
}

typedef struct daemon_status_fatal_snapshot {
    char filename[sizeof(session_status.fatal.filename)];
    char function[sizeof(session_status.fatal.function)];
    char errno_str[sizeof(session_status.fatal.errno_str)];
    char message[sizeof(session_status.fatal.message)];
    char stack_trace[sizeof(session_status.fatal.stack_trace)];
    char thread[sizeof(session_status.fatal.thread)];
    pid_t thread_id;
    long line;
    uint32_t worker_job_id;
} DAEMON_STATUS_FATAL_SNAPSHOT;

static DAEMON_STATUS_FATAL_SNAPSHOT fatal_snapshot = { 0 };

_Static_assert(__atomic_always_lock_free(sizeof(fatal_snapshot.filename[0]),
                                         &fatal_snapshot.filename[0]),
               "fatal snapshot bytes must be lock-free");
_Static_assert(__atomic_always_lock_free(sizeof(fatal_snapshot.thread_id),
                                         &fatal_snapshot.thread_id),
               "fatal snapshot thread id must be lock-free");
_Static_assert(__atomic_always_lock_free(sizeof(fatal_snapshot.line),
                                         &fatal_snapshot.line),
               "fatal snapshot line must be lock-free");
_Static_assert(__atomic_always_lock_free(sizeof(fatal_snapshot.worker_job_id),
                                         &fatal_snapshot.worker_job_id),
               "fatal snapshot worker id must be lock-free");

static void daemon_status_file_out_of_memory(void);

static void fatal_snapshot_store_string(char *dst, const char *src, size_t size) {
    if(!size)
        return;

    __atomic_store_n(&dst[0], '\0', __ATOMIC_RELEASE);

    if(!src)
        return;

    size_t i = 0;
    for(; i < size - 1 && src[i] ; i++)
        __atomic_store_n(&dst[i], src[i], __ATOMIC_RELEASE);

    __atomic_store_n(&dst[i], '\0', __ATOMIC_RELEASE);
}

static const char *fatal_snapshot_load_string(const char *src, char *dst, size_t size) {
    if(!size)
        return "";

    size_t i = 0;
    for(; i < size - 1 ; i++) {
        char c = __atomic_load_n(&src[i], __ATOMIC_ACQUIRE);
        dst[i] = c;

        if(!c)
            return dst;
    }

    dst[i] = '\0';
    return dst;
}

static void daemon_status_file_publish_fatal_snapshot(DAEMON_STATUS_FILE *ds) {
    fatal_snapshot_store_string(
        fatal_snapshot.filename, ds->fatal.filename, sizeof(fatal_snapshot.filename));
    fatal_snapshot_store_string(
        fatal_snapshot.function, ds->fatal.function, sizeof(fatal_snapshot.function));
    fatal_snapshot_store_string(
        fatal_snapshot.message, ds->fatal.message, sizeof(fatal_snapshot.message));
    fatal_snapshot_store_string(
        fatal_snapshot.errno_str, ds->fatal.errno_str, sizeof(fatal_snapshot.errno_str));
    fatal_snapshot_store_string(
        fatal_snapshot.stack_trace, ds->fatal.stack_trace, sizeof(fatal_snapshot.stack_trace));
    fatal_snapshot_store_string(fatal_snapshot.thread, ds->fatal.thread, sizeof(fatal_snapshot.thread));

    __atomic_store_n(&fatal_snapshot.thread_id, ds->fatal.thread_id, __ATOMIC_RELEASE);
    __atomic_store_n(&fatal_snapshot.line, ds->fatal.line, __ATOMIC_RELEASE);
    __atomic_store_n(&fatal_snapshot.worker_job_id, ds->fatal.worker_job_id, __ATOMIC_RELEASE);
}

static void copy_and_clean_thread_name_if_empty(DAEMON_STATUS_FILE *ds, const char *name) {
    if(ds->fatal.thread[0] && strcmp(ds->fatal.thread, "NO_NAME") != 0)
        return;

    if(!name || !*name) name = "NO_NAME";

    safecpy(ds->fatal.thread, name);

    // remove the variable part from the thread by removing [XXX] from it
    unsigned char *p = (unsigned char *)strchr(ds->fatal.thread, '[');
    if(p && isdigit(p[1]) && (isdigit(p[2]) || p[2] == ']'))
        *p = '\0';
}

static bool stack_trace_is_empty(DAEMON_STATUS_FILE *ds) {
    return !ds->fatal.stack_trace[0] || strncmp(ds->fatal.stack_trace, STACK_TRACE_INFO_PREFIX, strlen(STACK_TRACE_INFO_PREFIX)) == 0;
}

static void set_stack_trace_message_if_empty(DAEMON_STATUS_FILE *ds, const char *msg) {
    if(stack_trace_is_empty(ds))
        safecpy(ds->fatal.stack_trace, msg);
}

static void fill_dmi_info(DAEMON_STATUS_FILE *ds) {
    if(!ds) return;

    dmi_info_init(&ds->hw);
    os_dmi_info_get(&ds->hw);
    product_name_vendor_type(ds);
}

// --------------------------------------------------------------------------------------------------------------------
// json generation
// Each section is a separate function to stay within GCC's -fvar-tracking-assignments size limit.
// IMPORTANT: ALL functions here are called from signal handlers — no locks, no allocations.

static void dsf_json_agent(BUFFER *wb, DAEMON_STATUS_FILE *ds) {
    buffer_json_member_add_object(wb, "agent");
    {
        buffer_json_member_add_uuid(wb, "id", ds->host_id.uuid.uuid);

        if(ds->v >= 24 && ds->host_id.last_modified_ut)
            buffer_json_member_add_string(wb, "since", ds->host_id.last_modified_ut_rfc3339);

        buffer_json_member_add_uuid_compact(wb, "ephemeral_id", ds->invocation.uuid);
        buffer_json_member_add_string(wb, "version", ds->version);

        buffer_json_member_add_time_t(wb, "uptime", ds->uptime);

        buffer_json_member_add_uuid(wb, "node_id", ds->node_id.uuid);
        buffer_json_member_add_uuid(wb, "claim_id", ds->claim_id.uuid);
        buffer_json_member_add_uint64(wb, "restarts", ds->restarts);

        if(ds->v >= 24)
            buffer_json_member_add_uint64(wb, "crashes", ds->crashes);

        // Only include PID if we're at version 27 or later
        if(ds->v >= 27)
            buffer_json_member_add_uint64(wb, "pid", (uint64_t)ds->pid);

        if(ds->v >= 22) {
            buffer_json_member_add_uint64(wb, "posts", ds->posts);
            buffer_json_member_add_string(wb, "aclk", CLOUD_STATUS_2str(ds->cloud_status));
        }

        ND_PROFILE_2json(wb, "profile", ds->profile);
        buffer_json_member_add_string(wb, "status", DAEMON_STATUS_2str(ds->status));
        EXIT_REASON_2json(wb, "exit_reason", ds->exit_reason);

        buffer_json_member_add_string_or_empty(wb, "install_type", ds->install_type);

        if(ds->v >= 14) {
            buffer_json_member_add_string(wb, "db_mode", rrd_memory_mode_name(ds->db_mode));
            buffer_json_member_add_uint64(wb, "db_tiers", ds->db_tiers);
            buffer_json_member_add_boolean(wb, "kubernetes", ds->kubernetes);
        }

        if(ds->v >= 16)
            buffer_json_member_add_boolean(wb, "sentry_available", ds->sentry_available);

        if(ds->v >= 18) {
            buffer_json_member_add_int64(wb, "reliability", ds->reliability);
            buffer_json_member_add_string(wb, "stack_traces", ds->stack_traces);
        }

        buffer_json_member_add_object(wb, "timings");
        {
            buffer_json_member_add_time_t(wb, "init", ds->timings.init);
            buffer_json_member_add_time_t(wb, "exit", ds->timings.exit);

            if(ds->v >= 30)
                buffer_json_member_add_uint64(wb, "exit_ut", ds->timings.exit_ut);
        }
        buffer_json_object_close(wb);

        if(ds->v >= 30) {
            buffer_json_member_add_object(wb, "shutdown");
            {
                buffer_json_member_add_string(wb, "abandoned", ds->shutdown.abandoned);
                buffer_json_member_add_string(wb, "sqlite_unsafe", ds->shutdown.sqlite_unsafe);
            }
            buffer_json_object_close(wb);
        }
    }
    buffer_json_object_close(wb);
}

static void dsf_json_metrics(BUFFER *wb, DAEMON_STATUS_FILE *ds) {
    // Add metrics stats as a top-level node
    buffer_json_member_add_object(wb, "metrics");
    {
        buffer_json_member_add_object(wb, "nodes");
        {
            buffer_json_member_add_uint64(wb, "total", ds->metrics_metadata.nodes.total);
            buffer_json_member_add_uint64(wb, "receiving", ds->metrics_metadata.nodes.receiving);
            buffer_json_member_add_uint64(wb, "sending", ds->metrics_metadata.nodes.sending);
            buffer_json_member_add_uint64(wb, "archived", ds->metrics_metadata.nodes.archived);
        }
        buffer_json_object_close(wb);

        buffer_json_member_add_object(wb, "metrics");
        {
            buffer_json_member_add_uint64(wb, "collected", ds->metrics_metadata.metrics.collected);
            buffer_json_member_add_uint64(wb, "available", ds->metrics_metadata.metrics.available);
        }
        buffer_json_object_close(wb);

        buffer_json_member_add_object(wb, "instances");
        {
            buffer_json_member_add_uint64(wb, "collected", ds->metrics_metadata.instances.collected);
            buffer_json_member_add_uint64(wb, "available", ds->metrics_metadata.instances.available);
        }
        buffer_json_object_close(wb);

        buffer_json_member_add_object(wb, "contexts");
        {
            buffer_json_member_add_uint64(wb, "collected", ds->metrics_metadata.contexts.collected);
            buffer_json_member_add_uint64(wb, "available", ds->metrics_metadata.contexts.available);
        }
        buffer_json_object_close(wb);
    }
    buffer_json_object_close(wb);
}

static void dsf_json_host(BUFFER *wb, DAEMON_STATUS_FILE *ds) {
    buffer_json_member_add_object(wb, "host");
    {
        buffer_json_member_add_uuid_compact(wb, "id", ds->machine_id.uuid);
        buffer_json_member_add_string_or_empty(wb, "architecture", ds->architecture);
        buffer_json_member_add_string_or_empty(wb, "virtualization", ds->virtualization);
        buffer_json_member_add_string_or_empty(wb, "container", ds->container);
        buffer_json_member_add_time_t(wb, "uptime", ds->boottime);

        if(ds->v >= 20) {
            buffer_json_member_add_string_or_empty(wb, "timezone", ds->timezone);
            buffer_json_member_add_string_or_empty(wb, "cloud_provider", ds->cloud_provider_type);
            buffer_json_member_add_string_or_empty(wb, "cloud_instance", ds->cloud_instance_type);
            buffer_json_member_add_string_or_empty(wb, "cloud_region", ds->cloud_instance_region);
        }

        buffer_json_member_add_uint64(wb, "system_cpus", ds->system_cpus);

        buffer_json_member_add_object(wb, "boot");
        {
            buffer_json_member_add_uuid_compact(wb, "id", ds->boot_id.uuid);
        }
        buffer_json_object_close(wb);

        buffer_json_member_add_object(wb, "memory");
        if(OS_SYSTEM_MEMORY_OK(ds->memory)) {
            buffer_json_member_add_uint64(wb, "total", ds->memory.ram_total_bytes);
            buffer_json_member_add_uint64(wb, "free", ds->memory.ram_available_bytes);

            if(ds->v >= 21) {
                buffer_json_member_add_uint64(wb, "netdata", ds->netdata_max_rss);
                buffer_json_member_add_uint64(wb, "oom_protection", ds->oom_protection);
            }
        }
        buffer_json_object_close(wb);

        buffer_json_member_add_object(wb, "disk");
        {
            buffer_json_member_add_object(wb, "db");
            if (OS_SYSTEM_DISK_SPACE_OK(ds->var_cache)) {
                buffer_json_member_add_uint64(wb, "total", ds->var_cache.total_bytes);
                buffer_json_member_add_uint64(wb, "free", ds->var_cache.free_bytes);
                buffer_json_member_add_uint64(wb, "inodes_total", ds->var_cache.total_inodes);
                buffer_json_member_add_uint64(wb, "inodes_free", ds->var_cache.free_inodes);
                buffer_json_member_add_boolean(wb, "read_only", ds->var_cache.is_read_only);
            }
            buffer_json_object_close(wb);

            buffer_json_member_add_object(wb, "netdata");
            buffer_json_member_add_uint64(wb, "dbengine", ds->disk_footprint.dbengine);
            buffer_json_member_add_uint64(wb, "sqlite", ds->disk_footprint.sqlite);
            buffer_json_member_add_uint64(wb, "other", ds->disk_footprint.other);
            buffer_json_member_add_string(wb, "last_updated", ds->disk_footprint.last_updated_ut_rfc3339);
            buffer_json_object_close(wb);
        }
        buffer_json_object_close(wb);
    }
    buffer_json_object_close(wb);
}

static void dsf_json_os(BUFFER *wb, DAEMON_STATUS_FILE *ds) {
    buffer_json_member_add_object(wb, "os");
    {
        buffer_json_member_add_string(wb, "type", DAEMON_OS_TYPE_2str(ds->os_type));
        buffer_json_member_add_string_or_empty(wb, "kernel", ds->kernel_version);
        buffer_json_member_add_string_or_empty(wb, "name", ds->os_name);
        buffer_json_member_add_string_or_empty(wb, "version", ds->os_version);
        buffer_json_member_add_string_or_empty(wb, "family", ds->os_id);
        buffer_json_member_add_string_or_empty(wb, "platform", ds->os_id_like);
    }
    buffer_json_object_close(wb);
}

static void dsf_json_hw(BUFFER *wb, DAEMON_STATUS_FILE *ds) {
    buffer_json_member_add_object(wb, "hw");
    {
        buffer_json_member_add_object(wb, "sys");
        {
            buffer_json_member_add_string(wb, "vendor", ds->hw.sys.vendor);
            buffer_json_member_add_string(wb, "uuid", ds->hw.sys.uuid);
            // buffer_json_member_add_string(wb, "serial", ds->hw.sys.serial);
            // buffer_json_member_add_string(wb, "asset_tag", ds->hw.sys.asset_tag);
        }
        buffer_json_object_close(wb);

        buffer_json_member_add_object(wb, "product");
        {
            buffer_json_member_add_string(wb, "id", ds->hw.product.id);
            buffer_json_member_add_string(wb, "name", ds->hw.product.name);
            buffer_json_member_add_string(wb, "version", ds->hw.product.version);
            buffer_json_member_add_string(wb, "sku", ds->hw.product.sku);
            buffer_json_member_add_string(wb, "family", ds->hw.product.family);
        }
        buffer_json_object_close(wb);

        buffer_json_member_add_object(wb, "board");
        {
            buffer_json_member_add_string(wb, "name", ds->hw.board.name);
            buffer_json_member_add_string(wb, "version", ds->hw.board.version);
            buffer_json_member_add_string(wb, "vendor", ds->hw.board.vendor);
            // buffer_json_member_add_string(wb, "serial", ds->hw.board.serial);
            // buffer_json_member_add_string(wb, "asset_tag", ds->hw.board.asset_tag);
        }
        buffer_json_object_close(wb);

        buffer_json_member_add_object(wb, "chassis");
        {
            buffer_json_member_add_string(wb, "type", ds->hw.chassis.type);
            buffer_json_member_add_string(wb, "vendor", ds->hw.chassis.vendor);
            buffer_json_member_add_string(wb, "version", ds->hw.chassis.version);
            // buffer_json_member_add_string(wb, "serial", ds->hw.chassis.serial);
            // buffer_json_member_add_string(wb, "asset_tag", ds->hw.chassis.asset_tag);
        }
        buffer_json_object_close(wb);

        buffer_json_member_add_object(wb, "bios");
        {
            buffer_json_member_add_string(wb, "date", ds->hw.bios.date);
            buffer_json_member_add_string(wb, "release", ds->hw.bios.release);
            buffer_json_member_add_string(wb, "version", ds->hw.bios.version);
            buffer_json_member_add_string(wb, "vendor", ds->hw.bios.vendor);
        }
        buffer_json_object_close(wb);
    }
    buffer_json_object_close(wb);
}

static void dsf_json_product(BUFFER *wb, DAEMON_STATUS_FILE *ds) {
    buffer_json_member_add_object(wb, "product");
    {
        buffer_json_member_add_string(wb, "vendor", ds->product.vendor);
        buffer_json_member_add_string(wb, "id", ds->product.id);
        buffer_json_member_add_string(wb, "name", ds->product.name);
        buffer_json_member_add_string(wb, "type", ds->product.type);
    }
    buffer_json_object_close(wb);
}

static void dsf_json_fatal(BUFFER *wb, DAEMON_STATUS_FILE *ds) {
    buffer_json_member_add_object(wb, "fatal");
    {
        buffer_json_member_add_uint64(wb, "line", ds->fatal.line);
        buffer_json_member_add_string_or_empty(wb, "filename", ds->fatal.filename);
        buffer_json_member_add_string_or_empty(wb, "function", ds->fatal.function);
        buffer_json_member_add_string_or_empty(wb, "message", ds->fatal.message);
        buffer_json_member_add_string_or_empty(wb, "errno", ds->fatal.errno_str);
        buffer_json_member_add_string_or_empty(wb, "thread", ds->fatal.thread);
        buffer_json_member_add_uint64(wb, "thread_id", ds->fatal.thread_id);
        buffer_json_member_add_string_or_empty(wb, "stack_trace", ds->fatal.stack_trace);

        if(ds->v >= 16) {
            char signal_code[UINT64_MAX_LENGTH];
            SIGNAL_CODE_2str_h(ds->fatal.signal_code, signal_code, sizeof(signal_code));
            buffer_json_member_add_string_or_empty(wb, "signal_code", signal_code);
        }

        if(ds->v >= 17)
            buffer_json_member_add_boolean(wb, "sentry", ds->fatal.sentry);

        if(ds->v >= 18) {
            char buf[UINT64_HEX_MAX_LENGTH];

            if(ds->fatal.signal_code)
                print_uint64_hex(buf, ds->fatal.fault_address);
            else
                buf[0] = '\0';

            buffer_json_member_add_string(wb, "fault_address", buf);
        }

        if(ds->v >= 23)
            buffer_json_member_add_uint64(wb, "worker_job_id", ds->fatal.worker_job_id);
    }
    buffer_json_object_close(wb);
}

static void daemon_status_file_to_json(BUFFER *wb, DAEMON_STATUS_FILE *ds) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    dsf_acquire(*ds);

    buffer_json_member_add_string(wb, "@timestamp", ds->timestamp_ut_rfc3339);
    buffer_json_member_add_uint64(wb, "version", STATUS_FILE_VERSION);

    dsf_json_agent(wb, ds);
    dsf_json_metrics(wb, ds);
    dsf_json_host(wb, ds);
    dsf_json_os(wb, ds);
    dsf_json_hw(wb, ds);
    dsf_json_product(wb, ds);
    dsf_json_fatal(wb, ds);

    dsf_release(*ds);
}

// --------------------------------------------------------------------------------------------------------------------
// json parsing

static bool daemon_status_file_from_json(json_object *jobj, void *data, BUFFER *error) {
    char path[1024]; path[0] = '\0';

    DAEMON_STATUS_FILE *ds = data;

    // change management, version to know which fields to expect
    uint64_t version = 0;
    JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "version", version, error, JSONC_REQUIRED);
    ds->v = version;

    unsigned strict = JSONC_OPTIONAL; // allow missing fields and values
    unsigned required_v1 = version >= 1 ? strict : JSONC_OPTIONAL;
    unsigned required_v3 = version >= 3 ? strict : JSONC_OPTIONAL;
    unsigned required_v4 = version >= 4 ? strict : JSONC_OPTIONAL;
    unsigned required_v5 = version >= 5 ? strict : JSONC_OPTIONAL;
    unsigned required_v10 = version >= 10 ? strict : JSONC_OPTIONAL;
    unsigned required_v14 = version >= 14 ? strict : JSONC_OPTIONAL;
    unsigned required_v16 = version >= 16 ? strict : JSONC_OPTIONAL;
    unsigned required_v17 = version >= 17 ? strict : JSONC_OPTIONAL;
    unsigned required_v18 = version >= 18 ? strict : JSONC_OPTIONAL;
    unsigned required_v20 = version >= 20 ? strict : JSONC_OPTIONAL;
    unsigned required_v21 = version >= 21 ? strict : JSONC_OPTIONAL;
    unsigned required_v22 = version >= 22 ? strict : JSONC_OPTIONAL;
    unsigned required_v23 = version >= 23 ? strict : JSONC_OPTIONAL;
    unsigned required_v24 = version >= 24 ? strict : JSONC_OPTIONAL;
    unsigned required_v25 = version >= 25 ? strict : JSONC_OPTIONAL;
    unsigned required_v26 = version >= 26 ? strict : JSONC_OPTIONAL;
    unsigned required_v27 = version >= 27 ? strict : JSONC_OPTIONAL;
    unsigned required_v29 = version >= 29 ? strict : JSONC_OPTIONAL;
    unsigned required_v30 = version >= 30 ? strict : JSONC_OPTIONAL;

    // Parse timestamp
    JSONC_PARSE_TXT2RFC3339_USEC_OR_ERROR_AND_RETURN(jobj, path, "@timestamp", ds->timestamp_ut, error, required_v1);

    const char *profile_key = version >= 18 ? "profile" : "ND_profile";
    const char *status_key = version >= 18 ? "status" : "ND_status";
    const char *exit_reason_key = version >= 18 ? "exit_reason" : "ND_exit_reason";
    const char *node_id_key = version >= 18 ? "node_id" : "ND_node_id";
    const char *claim_id_key = version >= 18 ? "claim_id" : "ND_claim_id";
    const char *install_type_key = version >= 18 ? "install_type" : "ND_install_type";
    const char *timings_key = version >= 18 ? "timings" : "ND_timings";
    const char *restarts_key = version >= 18 ? "restarts" : "ND_restarts";
    const char *db_mode_key = version >= 18 ? "db_mode" : "ND_db_mode";
    const char *db_tiers_key = version >= 18 ? "db_tiers" : "ND_db_tiers";
    const char *kubernetes_key = version >= 18 ? "kubernetes" : "ND_kubernetes";
    const char *sentry_available_key = version >= 18 ? "sentry_available" : "ND_sentry_available";

    // Parse agent object
    JSONC_PARSE_SUBOBJECT(jobj, path, "agent", error, required_v1, {
        JSONC_PARSE_TXT2UUID_OR_ERROR_AND_RETURN(jobj, path, "id", ds->host_id.uuid.uuid, error, required_v1);

        if(version >= 24)
            JSONC_PARSE_TXT2RFC3339_USEC_OR_ERROR_AND_RETURN(jobj, path, "since", ds->host_id.last_modified_ut, error, required_v24);

        JSONC_PARSE_TXT2UUID_OR_ERROR_AND_RETURN(jobj, path, "ephemeral_id", ds->invocation.uuid, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "version", ds->version, error, required_v1);
        JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "uptime", ds->uptime, error, required_v1);

        JSONC_PARSE_ARRAY_OF_TXT2BITMAP_OR_ERROR_AND_RETURN(jobj, path, profile_key, ND_PROFILE_2id_one, ds->profile, error, required_v1);
        JSONC_PARSE_TXT2ENUM_OR_ERROR_AND_RETURN(jobj, path, status_key, DAEMON_STATUS_2id, ds->status, error, required_v1);
        JSONC_PARSE_ARRAY_OF_TXT2BITMAP_OR_ERROR_AND_RETURN(jobj, path, exit_reason_key, EXIT_REASON_2id_one, ds->exit_reason, error, required_v1);
        JSONC_PARSE_TXT2UUID_OR_ERROR_AND_RETURN(jobj, path, node_id_key, ds->node_id.uuid, error, required_v1);
        JSONC_PARSE_TXT2UUID_OR_ERROR_AND_RETURN(jobj, path, claim_id_key, ds->claim_id.uuid, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, install_type_key, ds->install_type, error, required_v3);

        JSONC_PARSE_SUBOBJECT(jobj, path, timings_key, error, required_v1, {
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "init", ds->timings.init, error, required_v1);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "exit", ds->timings.exit, error, required_v1);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "exit_ut", ds->timings.exit_ut, error, required_v30);
        });

        JSONC_PARSE_SUBOBJECT(jobj, path, "shutdown", error, required_v30, {
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "abandoned", ds->shutdown.abandoned, error, required_v30);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "sqlite_unsafe", ds->shutdown.sqlite_unsafe, error, required_v30);
        });

        if(version >= 4)
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, restarts_key, ds->restarts, error, required_v4);

        if(version >= 24)
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "crashes", ds->crashes, error, required_v24);
            
        // Only try to parse PID if we're at version 27 or later
        if(version >= 27)
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "pid", ds->pid, error, JSONC_OPTIONAL);

        if(version >= 22) {
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "posts", ds->posts, error, required_v22);
            JSONC_PARSE_TXT2ENUM_OR_ERROR_AND_RETURN(jobj, path, "aclk", CLOUD_STATUS_2id, ds->cloud_status, error, required_v22);
        }

        if(version >= 14) {
            JSONC_PARSE_TXT2ENUM_OR_ERROR_AND_RETURN(jobj, path, db_mode_key, rrd_memory_mode_id, ds->db_mode, error, required_v14);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, db_tiers_key, ds->db_tiers, error, required_v14);
            JSONC_PARSE_BOOL_OR_ERROR_AND_RETURN(jobj, path, kubernetes_key, ds->kubernetes, error, required_v14);
        }
        else {
            ds->db_mode = default_rrd_memory_mode;
            ds->db_tiers = nd_profile.storage_tiers;
            ds->kubernetes = false;
        }

        if(version >= 17)
            JSONC_PARSE_BOOL_OR_ERROR_AND_RETURN(jobj, path, sentry_available_key, ds->sentry_available, error, required_v17);
        else if(version == 16)
            JSONC_PARSE_BOOL_OR_ERROR_AND_RETURN(jobj, path, "ND_sentry", ds->sentry_available, error, required_v16);
        if(version >= 18) {
            JSONC_PARSE_INT64_OR_ERROR_AND_RETURN(jobj, path, "reliability", ds->reliability, error, required_v18);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "stack_traces", ds->stack_traces, error, required_v18);
        }
    });

    // Parse host object
    JSONC_PARSE_SUBOBJECT(jobj, path, "host", error, required_v1, {
        JSONC_PARSE_TXT2UUID_OR_ERROR_AND_RETURN(jobj, path, "id", ds->machine_id.uuid, error, required_v10);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "architecture", ds->architecture, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "virtualization", ds->virtualization, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "container", ds->container, error, required_v1);
        JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "uptime", ds->boottime, error, required_v1);
        JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "system_cpus", ds->system_cpus, error, required_v27);

        JSONC_PARSE_SUBOBJECT(jobj, path, "boot", error, required_v1, {
            JSONC_PARSE_TXT2UUID_OR_ERROR_AND_RETURN(jobj, path, "id", ds->boot_id.uuid, error, required_v1);
        });

        JSONC_PARSE_SUBOBJECT(jobj, path, "memory", error, required_v1, {
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "total", ds->memory.ram_total_bytes, error, JSONC_OPTIONAL);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "free", ds->memory.ram_available_bytes, error, JSONC_OPTIONAL);
            if(!OS_SYSTEM_MEMORY_OK(ds->memory))
                ds->memory = OS_SYSTEM_MEMORY_EMPTY;

            if(version >= 21) {
                JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "netdata", ds->netdata_max_rss, error, required_v21);
                JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "oom_protection", ds->oom_protection, error, required_v21);
            }
        });

        JSONC_PARSE_SUBOBJECT(jobj, path, "disk", error, required_v1, {
            JSONC_PARSE_SUBOBJECT(jobj, path, "db", error, required_v1, {
                JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "total", ds->var_cache.total_bytes, error, JSONC_OPTIONAL);
                JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "free", ds->var_cache.free_bytes, error, JSONC_OPTIONAL);
                JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "inodes_total", ds->var_cache.total_inodes, error, JSONC_OPTIONAL);
                JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "inodes_free", ds->var_cache.free_inodes, error, JSONC_OPTIONAL);
                JSONC_PARSE_BOOL_OR_ERROR_AND_RETURN(jobj, path, "read_only", ds->var_cache.is_read_only, error, JSONC_OPTIONAL);
                if(!OS_SYSTEM_DISK_SPACE_OK(ds->var_cache))
                    ds->var_cache = OS_SYSTEM_DISK_SPACE_EMPTY;
            });
            
            JSONC_PARSE_SUBOBJECT(jobj, path, "netdata", error, required_v27, {
                JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "dbengine", ds->disk_footprint.dbengine, error, required_v27);
                JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "sqlite", ds->disk_footprint.sqlite, error, required_v27);
                JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "other", ds->disk_footprint.other, error, required_v27);
                JSONC_PARSE_TXT2RFC3339_USEC_OR_ERROR_AND_RETURN(jobj, path, "last_updated", ds->disk_footprint.last_updated_ut, error, required_v27);
                // Don't reset if not OK since this is a new field
            });
        });

        if(version >= 20) {
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "timezone", ds->timezone, error, required_v20);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "cloud_provider", ds->cloud_provider_type, error, required_v20);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "cloud_instance", ds->cloud_instance_type, error, required_v20);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "cloud_region", ds->cloud_instance_region, error, required_v20);
        }
    });
    
    // Parse metrics metadata
    JSONC_PARSE_SUBOBJECT(jobj, path, "metrics", error, required_v27, {
        JSONC_PARSE_SUBOBJECT(jobj, path, "nodes", error, required_v27, {
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "total", ds->metrics_metadata.nodes.total, error, required_v27);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "receiving", ds->metrics_metadata.nodes.receiving, error, required_v27);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "sending", ds->metrics_metadata.nodes.sending, error, required_v27);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "archived", ds->metrics_metadata.nodes.archived, error, required_v27);
        });
        
        JSONC_PARSE_SUBOBJECT(jobj, path, "metrics", error, required_v27, {
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "collected", ds->metrics_metadata.metrics.collected, error, required_v27);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "available", ds->metrics_metadata.metrics.available, error, required_v27);
        });
        
        JSONC_PARSE_SUBOBJECT(jobj, path, "instances", error, required_v27, {
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "collected", ds->metrics_metadata.instances.collected, error, required_v27);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "available", ds->metrics_metadata.instances.available, error, required_v27);
        });
        
        JSONC_PARSE_SUBOBJECT(jobj, path, "contexts", error, required_v27, {
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "collected", ds->metrics_metadata.contexts.collected, error, required_v27);
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "available", ds->metrics_metadata.contexts.available, error, required_v27);
        });
    });

    // Parse os object
    JSONC_PARSE_SUBOBJECT(jobj, path, "os", error, required_v1, {
        JSONC_PARSE_TXT2ENUM_OR_ERROR_AND_RETURN(jobj, path, "type", DAEMON_OS_TYPE_2id, ds->os_type, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "kernel", ds->kernel_version, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "name", ds->os_name, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "version", ds->os_version, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "family", ds->os_id, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "platform", ds->os_id_like, error, required_v1);
    });

    // Parse the hw object
    JSONC_PARSE_SUBOBJECT(jobj, path, "hw", error, required_v25, {
        JSONC_PARSE_SUBOBJECT(jobj, path, "sys", error, required_v25, {
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "vendor", ds->hw.sys.vendor, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "uuid", ds->hw.sys.uuid, error, required_v27);
            // JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "serial", ds->hw.sys.serial, error, required_v26);
            // JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "asset_tag", ds->hw.sys.asset_tag, error, required_v27);
        });

        JSONC_PARSE_SUBOBJECT(jobj, path, "product", error, required_v25, {
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "id", ds->hw.product.id, error, required_v29);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "name", ds->hw.product.name, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "version", ds->hw.product.version, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "sku", ds->hw.product.sku, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "family", ds->hw.product.family, error, required_v25);
        });

        JSONC_PARSE_SUBOBJECT(jobj, path, "board", error, required_v25, {
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "name", ds->hw.board.name, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "version", ds->hw.board.version, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "vendor", ds->hw.board.vendor, error, required_v25);
            // JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "serial", ds->hw.board.serial, error, required_v26);
            // JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "asset_tag", ds->hw.board.asset_tag, error, required_v27);
        });

        JSONC_PARSE_SUBOBJECT(jobj, path, "chassis", error, required_v25, {
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "type", ds->hw.chassis.type, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "vendor", ds->hw.chassis.vendor, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "version", ds->hw.chassis.version, error, required_v25);
            // JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "serial", ds->hw.chassis.serial, error, required_v26);
            // JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "asset_tag", ds->hw.chassis.asset_tag, error, required_v27);
        });

        JSONC_PARSE_SUBOBJECT(jobj, path, "bios", error, required_v25, {
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "date", ds->hw.bios.date, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "release", ds->hw.bios.release, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "version", ds->hw.bios.version, error, required_v25);
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "vendor", ds->hw.bios.vendor, error, required_v25);
        });
    });

    // Parse product object
    JSONC_PARSE_SUBOBJECT(jobj, path, "product", error, required_v26, {
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "vendor", ds->product.vendor, error, required_v26);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "id", ds->product.id, error, required_v29);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "name", ds->product.name, error, required_v26);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "type", ds->product.type, error, required_v26);
    });
    
    // Parse fatal object
    JSONC_PARSE_SUBOBJECT(jobj, path, "fatal", error, required_v1, {
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "filename", ds->fatal.filename, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "function", ds->fatal.function, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "message", ds->fatal.message, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "stack_trace", ds->fatal.stack_trace, error, required_v1);
        JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "line", ds->fatal.line, error, required_v1);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "errno", ds->fatal.errno_str, error, required_v3);
        JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "thread", ds->fatal.thread, error, required_v5);

        if(version >= 16)
            JSONC_PARSE_TXT2ENUM_OR_ERROR_AND_RETURN(jobj, path, "signal_code", SIGNAL_CODE_2id_h, ds->fatal.signal_code, error, required_v16);

        if(version >= 17)
            JSONC_PARSE_BOOL_OR_ERROR_AND_RETURN(jobj, path, "sentry", ds->fatal.sentry, error, required_v17);

        if(version >= 18) {
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "thread_id", ds->fatal.thread_id, error, required_v18);

            char buf[UINT64_HEX_MAX_LENGTH];
            JSONC_PARSE_TXT2CHAR_OR_ERROR_AND_RETURN(jobj, path, "fault_address", buf, error, required_v18);
            if(buf[0])
                ds->fatal.fault_address = str2ull_encoded(buf);
            else
                ds->fatal.fault_address = 0;
        }

        if(version >= 23)
            JSONC_PARSE_UINT64_OR_ERROR_AND_RETURN(jobj, path, "worker_job_id", ds->fatal.worker_job_id, error, required_v23);
    });

    return true;
}

// --------------------------------------------------------------------------------------------------------------------
// get the current status

static void daemon_status_file_migrate_once(void) {
    FUNCTION_RUN_ONCE();

    daemon_status_file_session_status_writer_enter();
    dsf_acquire(last_session_status);
    dsf_acquire(session_status);

    safecpy(session_status.version, NETDATA_VERSION);
    session_status.machine_id = os_machine_id();

    {
        char *install_type = NULL, *prebuilt_arch = NULL, *prebuilt_dist = NULL;
        get_install_type_internal(&install_type, &prebuilt_arch, &prebuilt_dist);

        if(install_type)
            safecpy(session_status.install_type, install_type);

        freez(prebuilt_arch);
        freez(prebuilt_dist);
        freez(install_type);
    }

#if defined(ENABLE_SENTRY)
    session_status.sentry_available = true;
#else
    session_status.sentry_available = false;
#endif

    session_status.boot_id = os_boot_id();
    if(!UUIDeq(session_status.boot_id, last_session_status.boot_id) && os_boot_ids_match(session_status.boot_id, last_session_status.boot_id)) {
        // there is a slight difference in boot_id, but it is still the same boot
        // copy the last boot_id
        session_status.boot_id = last_session_status.boot_id;
    }

    session_status.claim_id = last_session_status.claim_id;
    session_status.node_id = last_session_status.node_id;
    session_status.host_id = *machine_guid_get();

    safecpy(session_status.architecture, last_session_status.architecture);
    safecpy(session_status.virtualization, last_session_status.virtualization);
    safecpy(session_status.container, last_session_status.container);
    safecpy(session_status.kernel_version, last_session_status.kernel_version);
    safecpy(session_status.os_name, last_session_status.os_name);
    safecpy(session_status.os_version, last_session_status.os_version);
    safecpy(session_status.os_id, last_session_status.os_id);
    safecpy(session_status.os_id_like, last_session_status.os_id_like);
    safecpy(session_status.timezone, last_session_status.timezone);
    safecpy(session_status.cloud_provider_type, last_session_status.cloud_provider_type);
    safecpy(session_status.cloud_instance_type, last_session_status.cloud_instance_type);
    safecpy(session_status.cloud_instance_region, last_session_status.cloud_instance_region);

    session_status.posts = last_session_status.posts;
    session_status.restarts = last_session_status.restarts + 1;
    session_status.crashes = last_session_status.crashes;
    session_status.reliability = last_session_status.reliability;

    if(daemon_status_file_has_last_crashed(&last_session_status))  {
        session_status.crashes++;
        if(session_status.reliability > 0) session_status.reliability = 0;
        session_status.reliability--;
    }
    else {
        if(session_status.reliability < 0) session_status.reliability = 0;
        session_status.reliability++;
    }

#ifdef HAVE_STACKTRACE
    safecpy(session_status.stack_traces, stacktrace_backend());
#endif

    fill_dmi_info(&session_status);

    dsf_release(last_session_status);
    dsf_release(session_status);
    daemon_status_file_session_status_writer_leave();
}

// call with the session status writer held
static void dsf_capture_sqlite_unsafe_reason(void) {
    const char *reason = sqlite_teardown_unsafe_reason();
    if(reason && !session_status.shutdown.sqlite_unsafe[0])
        safecpy(session_status.shutdown.sqlite_unsafe, reason);
}

// returns true when this call starts the shutdown (the first EXITING refresh)
static bool daemon_status_file_refresh(DAEMON_STATUS status) {
    usec_t now_ut = now_realtime_usec();
    bool exit_started = false;

    daemon_status_file_session_status_writer_enter();
    dsf_acquire(session_status);

#if defined(OS_LINUX)
    session_status.os_type = DAEMON_OS_TYPE_LINUX;
#elif defined(OS_FREEBSD)
    session_status.os_type = DAEMON_OS_TYPE_FREEBSD;
#elif defined(OS_MACOS)
    session_status.os_type = DAEMON_OS_TYPE_MACOS;
#elif defined(OS_WINDOWS)
    session_status.os_type = DAEMON_OS_TYPE_WINDOWS;
#endif

    if(!session_status.timings.init_started_ut)
        session_status.timings.init_started_ut = now_ut;

    if(status == DAEMON_STATUS_EXITING && !session_status.timings.exit_started_ut) {
        session_status.timings.exit_started_ut = now_ut;
        exit_started = true;
    }

    if(session_status.status == DAEMON_STATUS_INITIALIZING)
        session_status.timings.init = (time_t)((now_ut - session_status.timings.init_started_ut + USEC_PER_SEC/2) / USEC_PER_SEC);

    if(session_status.status == DAEMON_STATUS_EXITING)
        session_status.timings.exit = (time_t)((now_ut - session_status.timings.exit_started_ut + USEC_PER_SEC/2) / USEC_PER_SEC);

    session_status.host_id = *machine_guid_get();
    session_status.boottime = now_boottime_sec();
    session_status.uptime = now_realtime_sec() - netdata_start_time;
    session_status.timestamp_ut = now_ut;
    rfc3339_datetime_ut(session_status.timestamp_ut_rfc3339, sizeof(session_status.timestamp_ut_rfc3339),
                        session_status.timestamp_ut, 2, true);
    session_status.invocation = nd_log_get_invocation_id();
    session_status.db_mode = default_rrd_memory_mode;
    session_status.db_tiers = nd_profile.storage_tiers;
    session_status.pid = getpid();

    // we keep the highest cloud status, to know how the agent gets connected to netdata.cloud
    CLOUD_STATUS cs = cloud_status();
    if(!session_status.cloud_status ||                              // it is ok to overwrite this
        session_status.cloud_status == CLOUD_STATUS_AVAILABLE ||    // it is ok to overwrite this
        session_status.cloud_status == CLOUD_STATUS_OFFLINE ||      // it is ok to overwrite this
        cs == CLOUD_STATUS_BANNED ||                                // this is a final state
        cs == CLOUD_STATUS_ONLINE ||                                // this is a final state
        cs == CLOUD_STATUS_INDIRECT)                                // this is a final state
        session_status.cloud_status = cs;


#ifdef ENABLE_DBENGINE
    session_status.oom_protection = dbengine_out_of_memory_protection;
#else
    session_status.oom_protection = 0;
#endif
    
    OS_PROCESS_MEMORY proc_mem = os_process_memory(0);
    if(OS_PROCESS_MEMORY_OK(proc_mem))
        session_status.netdata_max_rss = proc_mem.max_rss;

    session_status.claim_id = claim_id_get_uuid();

    if(localhost) {
        if(!UUIDiszero(localhost->host_id))
            session_status.host_id.uuid = localhost->host_id;

        if(!UUIDiszero(localhost->node_id))
            session_status.node_id = localhost->node_id;
    }

    if(get_daemon_status_fields_from_system_info(&session_status))
        product_name_vendor_type(&session_status);

    {
        SYSTEM_TZ tz = system_tz_get();
        safecpy(session_status.timezone, tz.timezone);
        system_tz_free(&tz);
    }

    session_status.exit_reason = exit_initiated_get();
    session_status.profile = nd_profile_detect_and_configure(false);

    if(status != DAEMON_STATUS_NONE)
        session_status.status = status;

    session_status.memory = os_system_memory();
    session_status.var_cache = os_disk_space(netdata_configured_cache_dir);
    session_status.system_cpus = os_get_system_cpus();

    // On Windows a status transition runs on the SCM start/stop path, and
    // rrd_rdlock() inside rrdstats_metadata_collect() can block there (UV threads
    // hold rrd_wrlock() while loading metadata) past the SCM deadline (error 1053).
    // So only background refreshes (status == DAEMON_STATUS_NONE, outside init and
    // shutdown) collect metadata; transition snapshots may carry metadata from the
    // last periodic save (up to 15 minutes old). `status` is tested, not
    // session_status.status, because that was already assigned above.
    // Linux has no such deadline and collects on every refresh.
    if(
#if defined(OS_WINDOWS)
        status == DAEMON_STATUS_NONE && session_status.status != DAEMON_STATUS_INITIALIZING && !exit_initiated_get()
#else
        true
#endif
    )
        session_status.metrics_metadata = rrdstats_metadata_collect();

    // Update disk footprint at most once every 10 minutes (600 seconds).
    // Skip entirely during shutdown — dir_size_multiple walks the filesystem
    // and can block long enough to trigger error 1053.
    if (
#if defined(OS_WINDOWS)
        !exit_initiated_get()
#else
        true
#endif
    ) {
        if ((now_ut - session_status.disk_footprint.last_updated_ut) >= 600 * USEC_PER_SEC ||
            session_status.disk_footprint.last_updated_ut == 0) {
            // Calculate disk footprint by categories
            const char *dirs_to_measure[] = {
                netdata_configured_varlib_dir,
                netdata_configured_cache_dir
            };

            // Create patterns for different file types
            SIMPLE_PATTERN *dbengine_pattern = simple_pattern_create("*dbengine*/*.ndf *dbengine*/*.njf*", " ", SIMPLE_PATTERN_EXACT, false);
            SIMPLE_PATTERN *sqlite_pattern = simple_pattern_create("*.db *.wal *.shm", " ", SIMPLE_PATTERN_EXACT, false);

            // Get total size first
            DIR_SIZE total_size = dir_size_multiple(dirs_to_measure, 2, NULL, 0);

            // Get DBEngine files size
            DIR_SIZE dbengine_size = dir_size_multiple(dirs_to_measure, 2, dbengine_pattern, 0);
            session_status.disk_footprint.dbengine = dbengine_size.bytes;

            // Get SQLite files size
            DIR_SIZE sqlite_size = dir_size_multiple(dirs_to_measure, 2, sqlite_pattern, 0);
            session_status.disk_footprint.sqlite = sqlite_size.bytes;

            // Calculate other files (total - dbengine - sqlite)
            session_status.disk_footprint.other = total_size.bytes - dbengine_size.bytes - sqlite_size.bytes;

            // Update last updated timestamp
            session_status.disk_footprint.last_updated_ut = now_ut;
            rfc3339_datetime_ut(session_status.disk_footprint.last_updated_ut_rfc3339,
                                sizeof(session_status.disk_footprint.last_updated_ut_rfc3339),
                                session_status.disk_footprint.last_updated_ut, 2, true);

            // Clean up patterns
            simple_pattern_free(dbengine_pattern);
            simple_pattern_free(sqlite_pattern);
        }
    }

    if(status == DAEMON_STATUS_EXITING || status == DAEMON_STATUS_EXITED)
        dsf_capture_sqlite_unsafe_reason();

    dsf_release(session_status);
    daemon_status_file_session_status_writer_leave();

    return exit_started;
}

// --------------------------------------------------------------------------------------------------------------------
// load a saved status

static bool status_file_load_and_parse(const char *filename, void *data) {
    DAEMON_STATUS_FILE *status = data;

    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *error = buffer_create(0, NULL);

    if(!read_txt_file_to_buffer(filename, wb, 65536))
        return false;

    // Parse the JSON
    return json_parse_payload_or_error(wb, error, daemon_status_file_from_json, status) == HTTP_RESP_OK;
}

// --------------------------------------------------------------------------------------------------------------------
// save the current status

// Signal handlers capture stack traces and save the status file into this buffer, so it must never be reallocated
// (after a glibc heap abort the allocator lock may be held). JSON escaping turns a byte into at most 6 (\u00XX), and
// the keys and structure of the status file take about 5 KiB.
#define STATIC_SAVE_BUFFER_SIZE (64 * 1024)

_Static_assert(STATIC_SAVE_BUFFER_SIZE >= 6 * sizeof(DAEMON_STATUS_FILE) + 8192,
               "static_save_buffer must fit the worst-case status file JSON without growing");
_Static_assert(STATIC_SAVE_BUFFER_SIZE >= STACKTRACE_CAPTURE_MIN_BUFFER_SIZE,
               "static_save_buffer must fit a full stack trace without growing");
_Static_assert(sizeof(((DAEMON_STATUS_FILE *)0)->fatal.stack_trace) >= STACKTRACE_MAX_TEXT_LENGTH,
               "the status file must store a full stack trace");

static BUFFER *static_save_buffer = NULL;
static void static_save_buffer_init(void) {
    if (!static_save_buffer)
        static_save_buffer = buffer_create(STATIC_SAVE_BUFFER_SIZE, NULL);

    buffer_flush(static_save_buffer);
}

enum daemon_status_file_startup_save_state {
    DAEMON_STATUS_FILE_STARTUP_SAVE_WAITING,
    DAEMON_STATUS_FILE_STARTUP_SAVE_SUCCEEDED,
    DAEMON_STATUS_FILE_STARTUP_SAVE_CLOSED,
};

static uint32_t daemon_status_file_startup_save_state = DAEMON_STATUS_FILE_STARTUP_SAVE_WAITING;

_Static_assert(__atomic_always_lock_free(sizeof(daemon_status_file_startup_save_state),
                                         &daemon_status_file_startup_save_state),
               "signal-safe startup save state must be lock-free");

static void daemon_status_file_mark_startup_save_succeeded(void) {
    uint32_t expected = __atomic_load_n(&daemon_status_file_startup_save_state, __ATOMIC_RELAXED);
    if(expected != DAEMON_STATUS_FILE_STARTUP_SAVE_WAITING)
        return;

    __atomic_compare_exchange_n(&daemon_status_file_startup_save_state, &expected,
                                DAEMON_STATUS_FILE_STARTUP_SAVE_SUCCEEDED, false,
                                __ATOMIC_RELAXED, __ATOMIC_RELAXED);
}

static bool daemon_status_file_close_startup_save_gate(void) {
    return __atomic_exchange_n(&daemon_status_file_startup_save_state,
                               DAEMON_STATUS_FILE_STARTUP_SAVE_CLOSED,
                               __ATOMIC_RELAXED) == DAEMON_STATUS_FILE_STARTUP_SAVE_SUCCEEDED;
}

static void daemon_status_file_save(BUFFER *wb, DAEMON_STATUS_FILE *ds, bool log, bool progress) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    // wb should have enough space to hold the JSON content, to avoid any allocations

    // Signal callers pass the published snapshot, so this normal-context publisher is skipped there.
    if(ds == &session_status)
        daemon_status_file_publish_session_status_for_signals();

    buffer_flush(wb);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_DEFAULT);
    daemon_status_file_to_json(wb, ds);
    buffer_json_finalize(wb);

    if(progress)
        status_file_io_save(STATUS_PROGRESS_FILENAME, buffer_tostring(wb), buffer_strlen(wb), log, false);
    else if(status_file_io_save(STATUS_FILENAME, buffer_tostring(wb), buffer_strlen(wb), log, true))
        daemon_status_file_mark_startup_save_succeeded();
}

// --------------------------------------------------------------------------------------------------------------------
// POST the last status to agent-events

struct post_status_file_thread_data {
    const char *cause;
    const char *msg;
    ND_LOG_FIELD_PRIORITY priority;
    DAEMON_STATUS_FILE *status;
};

static const char *agent_health(DAEMON_STATUS_FILE *ds) {
    if(daemon_status_file_has_last_crashed(ds)) {
        // it crashed

        if(ds->restarts == 1)
            return "crash-first";
        else if(ds->reliability <= -2)
            return "crash-loop";
        else if(ds->reliability < 0)
            return "crash-repeated";
        else
            return "crash-entered";
    }

    // it didn't crash
    if(ds->restarts == 1)
        return "healthy-first";
    else if(ds->reliability >= 2)
        return "healthy-loop";
    else if(ds->reliability > 0)
        return "healthy-repeated";
    else
        return "healthy-recovered";
}

// Callback to discard curl response data.
// Without this, curl writes to stdout which can crash on Windows when running as a service.
static size_t post_status_file_discard_response(void *ptr, size_t size, size_t nmemb, void *userdata) {
    (void)ptr;
    (void)userdata;
    return size * nmemb;
}

static void post_status_file(struct post_status_file_thread_data *d) {
    daemon_status_file_startup_step("startup(crash reports json)");

    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    buffer_json_member_add_string(wb, "exit_cause", d->cause);
    buffer_json_member_add_string(wb, "message", d->msg);
    buffer_json_member_add_uint64(wb, "priority", d->priority);
    buffer_json_member_add_uint64(wb, "version_saved", d->status->v);
    buffer_json_member_add_string(wb, "agent_version_now", NETDATA_VERSION);
    buffer_json_member_add_uint64(wb, "agent_pid_now", getpid());
    buffer_json_member_add_boolean(wb, "host_memory_critical",
                                   OS_SYSTEM_MEMORY_OK(d->status->memory) && d->status->memory.ram_available_bytes <= d->status->oom_protection);
    uint64_t host_memory_free_percent;
    if(!parser_round_number_to_uint64(os_system_memory_available_percent(d->status->memory), &host_memory_free_percent))
        host_memory_free_percent = UINT64_MAX;
    buffer_json_member_add_uint64(wb, "host_memory_free_percent", host_memory_free_percent);
    buffer_json_member_add_string(wb, "agent_health", agent_health(d->status));
    daemon_status_file_to_json(wb, d->status);
    buffer_json_finalize(wb);

    const char *json_data = buffer_tostring(wb);

    CURL *curl = curl_easy_init();
    if(!curl)
        return;

    daemon_status_file_startup_step("startup(crash reports curl)");

    curl_easy_setopt(curl, CURLOPT_URL, "https://agent-events.netdata.cloud/agent-events");
    curl_easy_setopt(curl, CURLOPT_POST, 1L);
    curl_easy_setopt(curl, CURLOPT_POSTFIELDS, json_data);

    // Discard response data - without this curl writes to stdout which can crash
    // on Windows when running as a service or without a console
    curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, post_status_file_discard_response);
    curl_easy_setopt(curl, CURLOPT_WRITEDATA, NULL);

    // Prevent signal-based timeouts which can cause issues on Windows/MSYS2
    curl_easy_setopt(curl, CURLOPT_NOSIGNAL, 1L);

#if defined(OS_WINDOWS)
    // no CA bundle is shipped on Windows: trust the Windows certificate stores
    curl_easy_setopt(curl, CURLOPT_SSL_OPTIONS, (long)CURLSSLOPT_NATIVE_CA);
    curl_easy_setopt(curl, CURLOPT_PROXY_SSL_OPTIONS, (long)CURLSSLOPT_NATIVE_CA);
#endif

    struct curl_slist *headers = NULL;
    headers = curl_slist_append(headers, "Content-Type: application/json");
    curl_easy_setopt(curl, CURLOPT_HTTPHEADER, headers);
    curl_easy_setopt(curl, CURLOPT_TIMEOUT, 10L);

    CURLcode rc = curl_easy_perform(curl);
    if(rc == CURLE_OK) {
        daemon_status_file_startup_step("startup(crash reports dedup)");
        daemon_status_file_session_status_writer_enter();
        session_status.posts++;
        daemon_status_file_session_status_writer_leave();
        nd_log(NDLS_DAEMON, NDLP_INFO, "Posted last status to agent-events successfully.");
        uint64_t hash = daemon_status_file_hash(d->status, d->msg, d->cause);
        dedup_keep_hash(&session_status, hash, false, DEDUP_RELOAD_FROM_DISK);
        daemon_status_file_save(wb, &session_status, true, false);
    }
    else
        nd_log(NDLS_DAEMON, NDLP_INFO, "Failed to post last status to agent-events.");

    daemon_status_file_startup_step("startup(crash reports cleanup)");

    curl_easy_cleanup(curl);
    curl_slist_free_all(headers);
}

// --------------------------------------------------------------------------------------------------------------------
// check last status on startup and post-crash report

struct log_priority {
    ND_LOG_FIELD_PRIORITY user;
    ND_LOG_FIELD_PRIORITY post;
};

struct log_priority PRI_ALL_NORMAL      = { NDLP_NOTICE, NDLP_DEBUG };
struct log_priority PRI_USER_SHOULD_FIX = { NDLP_WARNING, NDLP_INFO };
struct log_priority PRI_FATAL           = { NDLP_ERR, NDLP_ERR };
struct log_priority PRI_DEADLY_SIGNAL   = { NDLP_CRIT, NDLP_CRIT };
struct log_priority PRI_KILLED_HARD     = { NDLP_ERR, NDLP_WARNING };

enum crash_report_t {
    DSF_REPORT_DISABLED = 0,
    DSF_REPORT_ALL,
    DSF_REPORT_CRASHES,
};

static enum crash_report_t check_crash_reports_config(void) {
    bool default_enabled = telemetry_enabled() ||
                           !UUIDiszero(session_status.node_id) || !UUIDiszero(last_session_status.node_id) ||
                           !UUIDiszero(session_status.claim_id) || !UUIDiszero(last_session_status.claim_id);

    const char *t = inicfg_get(&netdata_config, CONFIG_SECTION_GLOBAL, "crash reports", default_enabled ? "all" : "off");

    enum crash_report_t rc;
    if(!t || !*t)
        rc = default_enabled ? DSF_REPORT_ALL : DSF_REPORT_DISABLED;
    else if(strcmp(t, "all") == 0)
        rc = DSF_REPORT_ALL;
    else if(strcmp(t, "crashes") == 0)
        rc = DSF_REPORT_CRASHES;
    else
        rc = DSF_REPORT_DISABLED;

    return rc;
}

// Does the shutdown progress record carry newer information than the status file?
static bool status_file_progress_supersedes(const DAEMON_STATUS_FILE *status, const DAEMON_STATUS_FILE *progress) {
    // Only a record of the same session refines the status file; anything else is stale or not ours.
    if(UUIDiszero(progress->invocation) || !UUIDeq(status->invocation, progress->invocation))
        return false;

    // The status file got the first EXITING save before any progress save. It keeps precedence when it holds a
    // terminal record: the final EXITED save, or a crash/fatal/timeout record (no progress save follows a fatal,
    // and a deadly signal or a timeout may have reached a progress save too, without the crash details).
    return status->status != DAEMON_STATUS_EXITED && !(status->exit_reason & EXIT_REASON_ABNORMAL);
}

void daemon_status_file_init(void) {
    static_save_buffer_init();
    mallocz_register_out_of_memory_cb(daemon_status_file_out_of_memory);

    bool loaded = status_file_io_load(STATUS_FILENAME, status_file_load_and_parse, &last_session_status, true);

    // The progress record only refines a loaded status file of the same session: deleting the status file (e.g. to
    // reset the identity of a VM template) must not bring the previous session back. An unreadable one (empty after
    // a power loss) is ignored.
    DAEMON_STATUS_FILE *progress = callocz(1, sizeof(*progress));
    if(loaded && status_file_io_load(STATUS_PROGRESS_FILENAME, status_file_load_and_parse, progress, false) &&
        status_file_progress_supersedes(&last_session_status, progress))
        last_session_status = *progress;
    freez(progress);
    status_file_io_remove(STATUS_PROGRESS_FILENAME);

    daemon_status_dedup_load(false);

    // fill missing information on older versions of the status file

    if(last_session_status.v <= 26)
        fill_dmi_info(&last_session_status);

    if(last_session_status.v <= 27)
        last_session_status.system_cpus = os_get_system_cpus();

    // Regenerate RFC3339 strings from loaded timestamps for async-signal-safe compatibility
    // (these fields don't exist in saved JSON, they're runtime-only for signal handlers)
    if(last_session_status.timestamp_ut)
        rfc3339_datetime_ut(last_session_status.timestamp_ut_rfc3339,
                            sizeof(last_session_status.timestamp_ut_rfc3339),
                            last_session_status.timestamp_ut, 2, true);

    if(last_session_status.host_id.last_modified_ut)
        rfc3339_datetime_ut(last_session_status.host_id.last_modified_ut_rfc3339,
                            sizeof(last_session_status.host_id.last_modified_ut_rfc3339),
                            last_session_status.host_id.last_modified_ut, 2, true);

    if(last_session_status.disk_footprint.last_updated_ut)
        rfc3339_datetime_ut(last_session_status.disk_footprint.last_updated_ut_rfc3339,
                            sizeof(last_session_status.disk_footprint.last_updated_ut_rfc3339),
                            last_session_status.disk_footprint.last_updated_ut, 2, true);

    daemon_status_file_migrate_once();
    daemon_status_file_publish_session_status_for_signals();
}

void daemon_status_file_check_crash(void) {
    struct log_priority pri = PRI_ALL_NORMAL;

    bool new_version = strcmp(last_session_status.version, session_status.version) != 0;
    bool this_is_a_crash = false;
    bool no_previous_status = false;
    bool dump_json = true;
    const char *msg = "", *cause = "";
    switch(last_session_status.status) {
        default:
        case DAEMON_STATUS_NONE:
            // probably a previous version of netdata was running
            cause = "no last status";
            msg = "No status found for the previous Netdata session (new Netdata, or older version)";
            no_previous_status = true;
            break;

        case DAEMON_STATUS_EXITED:
            if(last_session_status.exit_reason == EXIT_REASON_NONE) {
                cause = "exit no reason";
                msg = "Netdata was last stopped gracefully, without setting a reason";
                if(!last_session_status.timestamp_ut)
                    dump_json = false;
            }
            else if(is_deadly_signal(last_session_status.exit_reason)) {
                cause = "deadly signal and exit";
                msg = "Netdata was last stopped gracefully after receiving a deadly signal";
                pri = PRI_DEADLY_SIGNAL;
                this_is_a_crash = true;
            }
            else if(last_session_status.exit_reason != EXIT_REASON_NONE &&
                     !is_exit_reason_normal(last_session_status.exit_reason)) {
                cause = "fatal and exit";
                msg = "Netdata was last stopped gracefully after it encountered a fatal error";
                pri = PRI_FATAL;
                this_is_a_crash = true;
            }
            else if(last_session_status.exit_reason & EXIT_REASON_SYSTEM_SHUTDOWN) {
                cause = "exit on system shutdown";
                msg = "Netdata has gracefully stopped due to system shutdown";
            }
            else if(last_session_status.exit_reason & EXIT_REASON_UPDATE) {
                cause = "exit to update";
                msg = "Netdata has gracefully restarted to update to a new version";
            }
            else if(new_version) {
                cause = "exit and updated";
                msg = "Netdata has gracefully restarted and updated to a new version";
                last_session_status.exit_reason |= EXIT_REASON_UPDATE;
            }
            else {
                cause = "exit instructed";
                msg = "Netdata was last stopped gracefully";
            }
            break;

        case DAEMON_STATUS_INITIALIZING:
            if (last_session_status.exit_reason == EXIT_REASON_NONE &&
                     !UUIDiszero(session_status.boot_id) &&
                     !UUIDiszero(last_session_status.boot_id) &&
                     !os_boot_ids_match(session_status.boot_id, last_session_status.boot_id)) {
                cause = "abnormal power off";
                msg = "The system was abnormally powered off while Netdata was starting";
                pri = PRI_USER_SHOULD_FIX;
            }
            else if(is_deadly_signal(last_session_status.exit_reason)) {
                cause = "deadly signal on start";
                msg = "Netdata was last crashed while starting after receiving a deadly signal";
                pri = PRI_DEADLY_SIGNAL;
                this_is_a_crash = true;
            }
            else if (last_session_status.exit_reason & EXIT_REASON_OUT_OF_MEMORY) {
                cause = "out of memory";
                msg = "Netdata was last crashed while starting, because it couldn't allocate memory";
                pri = PRI_USER_SHOULD_FIX;
            }
            else if (last_session_status.exit_reason & EXIT_REASON_ALREADY_RUNNING) {
                cause = "already running";
                msg = "Netdata couldn't start, because it was already running";
                pri = PRI_USER_SHOULD_FIX;
            }
            else if (OS_SYSTEM_DISK_SPACE_OK(last_session_status.var_cache) &&
                last_session_status.var_cache.is_read_only) {
                cause = "disk read-only";
                msg = "Netdata couldn't start because the disk is readonly";
                pri = PRI_USER_SHOULD_FIX;
            }
            else if (OS_SYSTEM_DISK_SPACE_OK(last_session_status.var_cache) &&
                last_session_status.var_cache.free_bytes == 0) {
                cause = "disk full";
                msg = "Netdata couldn't start because the disk is full";
                pri = PRI_USER_SHOULD_FIX;
            }
            else if (OS_SYSTEM_DISK_SPACE_OK(last_session_status.var_cache) &&
                     last_session_status.var_cache.free_bytes < 10 * 1024 * 1024) {
                cause = "disk almost full";
                msg = "Netdata couldn't start while the disk is almost full";
                pri = PRI_USER_SHOULD_FIX;
            }
            else if (last_session_status.exit_reason != EXIT_REASON_NONE &&
                     !is_exit_reason_normal(last_session_status.exit_reason)) {
                cause = "fatal on start";
                msg = "Netdata was last crashed while starting, because of a fatal error";
                pri = PRI_FATAL;
            }
            else {
                cause = "killed hard on start";
                msg = "Netdata was last killed/crashed while starting";
                pri = PRI_KILLED_HARD;
            }
            this_is_a_crash = true;
            break;

        case DAEMON_STATUS_EXITING:
            if(is_deadly_signal(last_session_status.exit_reason)) {
                cause = "deadly signal on exit";
                msg = "Netdata was last crashed while exiting after receiving a deadly signal";
                pri = PRI_DEADLY_SIGNAL;
            }
            else if(last_session_status.exit_reason & EXIT_REASON_SHUTDOWN_TIMEOUT) {
                cause = "exit timeout";
                msg = "Netdata was last killed because it couldn't shutdown on time";
                pri = PRI_FATAL;
            }
            else if(last_session_status.exit_reason != EXIT_REASON_NONE &&
                !is_exit_reason_normal(last_session_status.exit_reason)) {
                cause = "fatal on exit";
                msg = "Netdata was last killed/crashed while exiting after encountering an error";
                pri = PRI_FATAL;
            }
            else if(last_session_status.exit_reason & EXIT_REASON_SYSTEM_SHUTDOWN) {
                cause = "killed hard on shutdown";
                msg = "Netdata was last killed/crashed while exiting due to system shutdown";
                pri = PRI_KILLED_HARD;
            }
            else if(new_version || (last_session_status.exit_reason & EXIT_REASON_UPDATE)) {
                cause = "killed hard on update";
                msg = "Netdata was last killed/crashed while exiting to update to a new version";
                pri = PRI_KILLED_HARD;
            }
            else {
                cause = "killed hard on exit";
                msg = "Netdata was last killed/crashed while it was instructed to exit";
                pri = PRI_KILLED_HARD;
            }
            this_is_a_crash = true;
            break;

        case DAEMON_STATUS_RUNNING: {
            if (last_session_status.exit_reason == EXIT_REASON_NONE &&
                !UUIDiszero(session_status.boot_id) &&
                !UUIDiszero(last_session_status.boot_id) &&
                !os_boot_ids_match(session_status.boot_id, last_session_status.boot_id)) {
                cause = "abnormal power off";
                msg = "The system was abnormally powered off while Netdata was running";
                pri = PRI_USER_SHOULD_FIX;
            }
            else if (last_session_status.exit_reason & EXIT_REASON_OUT_OF_MEMORY) {
                cause = "out of memory";
                msg = "Netdata was last crashed because it couldn't allocate memory";
                pri = PRI_USER_SHOULD_FIX;
            }
            else if(is_deadly_signal(last_session_status.exit_reason)) {
                cause = "deadly signal";
                msg = "Netdata was last crashed after receiving a deadly signal";
                pri = PRI_DEADLY_SIGNAL;
                this_is_a_crash = true;
            }
            else if (last_session_status.exit_reason != EXIT_REASON_NONE &&
                     !is_exit_reason_normal(last_session_status.exit_reason)) {
                cause = "killed fatal";
                msg = "Netdata was last crashed due to a fatal error";
                pri = PRI_FATAL;
            }
            else if (OS_SYSTEM_MEMORY_OK(last_session_status.memory) &&
                     last_session_status.memory.ram_available_bytes <= last_session_status.oom_protection) {
                cause = "killed hard low ram";
                msg = "Netdata was last killed/crashed while available memory was critically low";
                pri = PRI_KILLED_HARD;
                this_is_a_crash = true;
            }
            else {
                cause = "killed hard";
                msg = "Netdata was last killed/crashed while operating normally";
                pri = PRI_KILLED_HARD;
                this_is_a_crash = true;
            }
            break;
        }
    }

    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_DEFAULT);
    if(dump_json)
        daemon_status_file_to_json(wb, &last_session_status);
    buffer_json_finalize(wb);

    ND_LOG_STACK lgs[] = {
        ND_LOG_FIELD_UUID(NDF_MESSAGE_ID, &netdata_startup_msgid),
        ND_LOG_FIELD_END(),
    };
    ND_LOG_STACK_PUSH(lgs);

    nd_log(NDLS_DAEMON, pri.user,
           "Netdata Agent version '%s' is starting...\n"
           "Last exit status: %s (%s):\n\n%s",
           NETDATA_VERSION, msg, cause, buffer_tostring(wb));

    daemon_status_file_startup_step("startup(crash reports check)");
    bool current_status_saved = daemon_status_file_close_startup_save_gate();

    enum crash_report_t r = check_crash_reports_config();
    if( // must be first for netdata.conf option to be used
        (r == DSF_REPORT_ALL || (this_is_a_crash && r == DSF_REPORT_CRASHES)) &&

        // we have a previous status, or we managed to save the current one
        (!no_previous_status || current_status_saved) &&

        // we have more than 2 restarts, or this is not a CI run
        (last_session_status.restarts > 1 || !nd_is_running_under_ci()) &&

        // we have not reported this
        !dedup_already_posted(&session_status, daemon_status_file_hash(&last_session_status, msg, cause), false, DEDUP_RELOAD_FROM_DISK)

        ) {
        daemon_status_file_startup_step("startup(crash reports prep)");

        netdata_ssl_initialize_openssl();

        if(no_previous_status) {
            last_session_status = session_status;
            last_session_status.status = DAEMON_STATUS_NONE;
            last_session_status.exit_reason = 0;
            memset(&last_session_status.fatal, 0, sizeof(last_session_status.fatal));
        }

        struct post_status_file_thread_data d = {
            .cause = cause,
            .msg = msg,
            .status = &last_session_status,
            .priority = pri.post,
        };

        post_status_file(&d);

        // MacOS crashes when starting under launchctl, when we create a thread to post the status file,
        // so we post the status file synchronously, with a timeout of 10 seconds.
    }
}

NEVER_INLINE
static void daemon_status_file_save_twice_if_we_can_get_stack_trace(BUFFER *wb, DAEMON_STATUS_FILE *ds, bool force) {
    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    bool live_session_status = ds == &session_status;
    if(live_session_status)
        daemon_status_file_session_status_writer_enter();

#ifdef HAVE_STACKTRACE
    if(stacktrace_available())
        set_stack_trace_message_if_empty(ds, STACK_TRACE_INFO_PREFIX "will now attempt to get stack trace - if you see this message, we couldn't get it.");
    else
#endif
        set_stack_trace_message_if_empty(ds, STACK_TRACE_INFO_PREFIX "no stack trace backend available");
    daemon_status_file_publish_fatal_snapshot(ds);

    if(live_session_status)
        daemon_status_file_session_status_writer_leave();

    // save it without a stack trace to be sure we will have the event
    daemon_status_file_save(wb, ds, false, false);

    if(!stack_trace_is_empty(ds) && !force)
        return;

    buffer_flush(wb);

#ifdef HAVE_STACKTRACE
    stacktrace_capture(wb);

    // Store the first netdata function from the stack trace if available
    const char *first_nd_fn = stacktrace_root_cause_function();

    if(live_session_status)
        daemon_status_file_session_status_writer_enter();

    if (first_nd_fn && *first_nd_fn &&
        (!ds->fatal.function[0] || strncmp(ds->fatal.function, "thread:", 7) == 0))
        safecpy(ds->fatal.function, first_nd_fn);
    daemon_status_file_publish_fatal_snapshot(ds);
#else
    if(live_session_status)
        daemon_status_file_session_status_writer_enter();
#endif

    if(buffer_strlen(wb) > 0) {
        safecpy(ds->fatal.stack_trace, buffer_tostring(wb));
        daemon_status_file_publish_fatal_snapshot(ds);

        if(live_session_status)
            daemon_status_file_session_status_writer_leave();

        daemon_status_file_save(wb, ds, false, false);
    }
    else if(live_session_status)
        daemon_status_file_session_status_writer_leave();

    errno_clear();
}

// --------------------------------------------------------------------------------------------------------------------
// ng_log() hook for receiving fatal message information

NEVER_INLINE
void daemon_status_file_register_fatal(const char *filename, const char *function, const char *message, const char *errno_str, long line) {
    FUNCTION_RUN_ONCE();

    daemon_status_file_session_status_writer_enter();
    dsf_acquire(session_status);
    spinlock_lock(&session_status.fatal.spinlock);

    exit_initiated_add(EXIT_REASON_FATAL);
    session_status.exit_reason |= EXIT_REASON_FATAL;

    if(!session_status.fatal.thread_id)
        session_status.fatal.thread_id = gettid_cached();

    copy_and_clean_thread_name_if_empty(&session_status, nd_thread_tag());

    if(filename && *filename)
        safecpy(session_status.fatal.filename, filename);

    if(function && *function)
        safecpy(session_status.fatal.function, function);

    if(message && *message)
        safecpy(session_status.fatal.message, message);

    if(errno_str && *errno_str)
        safecpy(session_status.fatal.errno_str, errno_str);

    if(!session_status.fatal.worker_job_id)
        session_status.fatal.worker_job_id = workers_get_last_job_id();

    if(line)
        session_status.fatal.line = line;

    daemon_status_file_publish_fatal_snapshot(&session_status);

    spinlock_unlock(&session_status.fatal.spinlock);
    dsf_release(session_status);
    daemon_status_file_session_status_writer_leave();

    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    daemon_status_file_save_twice_if_we_can_get_stack_trace(wb, &session_status, false);

    freez((void *)filename);
    freez((void *)function);
    freez((void *)message);
    freez((void *)errno_str);

#ifdef ENABLE_SENTRY
    nd_sentry_add_fatal_message_as_breadcrumb();
#endif
}

// --------------------------------------------------------------------------------------------------------------------

void daemon_status_file_update_status(DAEMON_STATUS status) {
    int saved_errno = errno;
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    bool exit_started = daemon_status_file_refresh(status);

    // The first EXITING save records why we exit and goes to the status file, synced. The ones after it are progress
    // saves, one before every shutdown step: they only need to survive a process kill (docker stop gives 10 s, then
    // SIGKILL), which keeps what was written in the page cache. An fsync per step costs 150-400 ms on a slow disk,
    // enough to push a shutdown past the kill, so they go unsynced to the progress file. The final EXITED save and
    // the crash/timeout saves go to the status file, synced.
    bool progress = status == DAEMON_STATUS_EXITING && !exit_started;
    daemon_status_file_save(wb, &session_status, true, progress);
    errno = saved_errno;
}

static void daemon_status_file_out_of_memory(void) {
    FUNCTION_RUN_ONCE();

    // DO NOT ALLOCATE IN THIS FUNCTION - WE DON'T HAVE ANY MEMORY AVAILABLE!

    // the buffer should already be allocated, so this should normally do nothing
    static_save_buffer_init();

    daemon_status_file_session_status_writer_enter();
    dsf_acquire(session_status);
    exit_initiated_add(EXIT_REASON_OUT_OF_MEMORY);
    session_status.exit_reason |= EXIT_REASON_OUT_OF_MEMORY;
    dsf_release(session_status);
    daemon_status_file_session_status_writer_leave();

    daemon_status_file_save_twice_if_we_can_get_stack_trace(static_save_buffer, &session_status, true);
}

static bool daemon_status_file_deadly_signal_received_once = false;

_Static_assert(__atomic_always_lock_free(sizeof(daemon_status_file_deadly_signal_received_once),
                                         &daemon_status_file_deadly_signal_received_once),
               "deadly signal one-shot state must be lock-free");

NEVER_INLINE
bool daemon_status_file_deadly_signal_received(EXIT_REASON reason, SIGNAL_CODE code, void *fault_address, bool chained_handler) {
    if(__atomic_exchange_n(&daemon_status_file_deadly_signal_received_once, true, __ATOMIC_RELAXED))
        return true;

    // IMPORTANT: NO LOCKS OR ALLOCATIONS HERE, THIS FUNCTION IS CALLED FROM SIGNAL HANDLERS
    // THIS FUNCTION MUST USE ONLY ASYNC-SIGNAL-SAFE OPERATIONS

    daemon_status_file_freeze_signal_snapshots();
    DAEMON_STATUS_FILE *ds = daemon_status_file_signal_status();

    dsf_acquire(*ds);

    exit_initiated_add(reason);
    ds->exit_reason |= reason;
    ds->fatal.sentry = chained_handler;

    if(code)
        ds->fatal.signal_code = code;

    if(fault_address)
        ds->fatal.fault_address = (uintptr_t)fault_address;

    if(!ds->fatal.thread_id)
        ds->fatal.thread_id = gettid_cached();

    if(!ds->fatal.worker_job_id)
        ds->fatal.worker_job_id = workers_get_last_job_id();

    copy_and_clean_thread_name_if_empty(ds, nd_thread_tag_async_safe());

    if(!ds->fatal.function[0] ||
        strncmp(ds->fatal.function, "startup(", 8) == 0 ||
        strncmp(ds->fatal.function, "shutdown(", 9) == 0) {
        size_t len = 0;
        len = strcatz(ds->fatal.function, len, "thread:", sizeof(ds->fatal.function));
        len = strcatz(ds->fatal.function, len, ds->fatal.thread, sizeof(ds->fatal.function));
        if(ds->fatal.worker_job_id <= WORKER_UTILIZATION_MAX_JOB_TYPES) {
            len = strcatz(ds->fatal.function, len, ":", sizeof(ds->fatal.function));
            char worker_job_id[UINT64_MAX_LENGTH];
            print_uint64(worker_job_id, ds->fatal.worker_job_id);
            strcatz(ds->fatal.function, len, worker_job_id, sizeof(ds->fatal.function));
        }
    }

    daemon_status_file_publish_fatal_snapshot(ds);

    dsf_release(*ds);

    // the buffer should already be allocated, so this should normally do nothing
    static_save_buffer_init();

    // deduplicate the crash for sentry
    bool duplicate = false;
    if(chained_handler) {
        uint64_t hash = daemon_status_file_hash(ds, NULL, NULL);
        // Loading from disk is not async-signal-safe; use the table loaded during normal startup.
        duplicate = dedup_already_posted(ds, hash, true, DEDUP_USE_LOADED);
        if (!duplicate) {
            // save this hash, so that we won't post it again to sentry
            dedup_keep_hash(ds, hash, true, DEDUP_USE_LOADED);
        }
    }

#ifdef HAVE_STACKTRACE
#if defined(OS_WINDOWS)
    // THE FOLLOWING CODE IS NOT ASYNC-SIGNAL-SAFE on MSYS2 due to internal locking in the runtime.
    // This can cause a deadlock when a signal is received while the lock is held.
    // The code is commented out to prevent the deadlock, at the cost of not saving the status file on a crash.
#else
    // SIGABRT is not excluded: fatal() stores its stack before it aborts, so stack_trace_is_empty() skips it,
    // while an abort() from a library (glibc heap checks, assert, std::terminate, libuv) has no stack yet.
    bool safe_to_get_stack_trace = stacktrace_capture_is_async_signal_safe();
    bool get_stack_trace = stacktrace_available() && safe_to_get_stack_trace && stack_trace_is_empty(ds);

    // save it
    if(get_stack_trace)
        daemon_status_file_save_twice_if_we_can_get_stack_trace(static_save_buffer, ds, true);
    else {
        if (!stacktrace_available())
            set_stack_trace_message_if_empty(ds, STACK_TRACE_INFO_PREFIX "no stack trace backend available");
        else
            set_stack_trace_message_if_empty(ds, STACK_TRACE_INFO_PREFIX "not safe to get a stack trace for this signal using this backend");

        daemon_status_file_save(static_save_buffer, ds, false, false);
    }
#endif // defined(OS_WINDOWS)
#endif // HAVE_STACKTRACE

    return duplicate;
}

// --------------------------------------------------------------------------------------------------------------------
// shutdown related functions

static SPINLOCK shutdown_timeout_spinlock = SPINLOCK_INITIALIZER;

NEVER_INLINE
void daemon_status_file_shutdown_timeout(const char *step, BUFFER *trace) {
    FUNCTION_RUN_ONCE();

    spinlock_lock(&shutdown_timeout_spinlock);

    daemon_status_file_session_status_writer_enter();
    dsf_acquire(session_status);
    exit_initiated_add(EXIT_REASON_SHUTDOWN_TIMEOUT);
    session_status.exit_reason |= EXIT_REASON_SHUTDOWN_TIMEOUT;
    if(trace && buffer_strlen(trace) && stack_trace_is_empty(&session_status)) {
        const char *timings = buffer_tostring(trace);
        size_t rolling_header_length = strlen(DAEMON_STATUS_FILE_ROLLING_SHUTDOWN_TIMINGS_HEADER);

        if(strncmp(timings, DAEMON_STATUS_FILE_ROLLING_SHUTDOWN_TIMINGS_HEADER, rolling_header_length) == 0)
            snprintfz(session_status.fatal.stack_trace, sizeof(session_status.fatal.stack_trace),
                      "shutdown timings:%s", &timings[rolling_header_length]);
        else if(strncmp(timings, STACK_TRACE_INFO_PREFIX, strlen(STACK_TRACE_INFO_PREFIX)) == 0)
            snprintfz(session_status.fatal.stack_trace, sizeof(session_status.fatal.stack_trace),
                      "shutdown timings: %s", &timings[strlen(STACK_TRACE_INFO_PREFIX)]);
        else
            safecpy(session_status.fatal.stack_trace, timings);
    }

    if(step && *step && !session_status.fatal.message[0])
        snprintfz(session_status.fatal.message, sizeof(session_status.fatal.message),
                  "shutdown timed out at step: %s", step);

    safecpy(session_status.fatal.function, "shutdown_timeout");
    dsf_capture_sqlite_unsafe_reason();
    dsf_release(session_status);
    daemon_status_file_publish_fatal_snapshot(&session_status);
    daemon_status_file_session_status_writer_leave();

    static_save_buffer_init();
    daemon_status_file_save(static_save_buffer, &session_status, false, false);

    // keep the spinlock locked, to prevent further steps updating the status
}

void daemon_status_file_shutdown_step(const char *step, const char *step_timings) {
    if(session_status.fatal.filename[0] || !spinlock_trylock(&shutdown_timeout_spinlock))
        // we have a fatal logged
        return;

    daemon_status_file_session_status_writer_enter();

    if(step != NULL)
        snprintfz(session_status.fatal.function, sizeof(session_status.fatal.function), "shutdown(%s)", step);
    else
        session_status.fatal.function[0] = '\0';

    if(step_timings && *step_timings && stack_trace_is_empty(&session_status))
        safecpy(session_status.fatal.stack_trace, step_timings);

    daemon_status_file_publish_fatal_snapshot(&session_status);
    daemon_status_file_session_status_writer_leave();

    daemon_status_file_update_status(DAEMON_STATUS_EXITING);

    spinlock_unlock(&shutdown_timeout_spinlock);
}

// --------------------------------------------------------------------------------------------------------------------

bool daemon_status_file_has_last_crashed(DAEMON_STATUS_FILE *ds) {
    if(!ds) ds = &last_session_status;

    return (ds->status != DAEMON_STATUS_NONE && ds->status != DAEMON_STATUS_EXITED) ||
           !is_exit_reason_normal(ds->exit_reason);
}

bool daemon_status_file_was_incomplete_shutdown(void) {
    return last_session_status.status == DAEMON_STATUS_EXITING;
}

// The shutdown watcher records how long a completed shutdown took, right before it saves DAEMON_STATUS_EXITED.
// The next start imports it into the agent event log (see daemon_status_file_last_shutdown_duration_ut()).
// Shutdown itself must not write it to SQLite: by then threads that shutdown gave up on may still hold db_meta,
// and a write would wait for them until the shutdown watchdog aborts the agent.
void daemon_status_file_set_shutdown_duration_ut(usec_t duration_ut) {
    daemon_status_file_session_status_writer_enter();
    session_status.timings.exit_ut = duration_ut;
    daemon_status_file_session_status_writer_leave();
}

// A bounded shutdown wait gave up on still-running services (service_wait_exit()). Appended in step order, so the
// status file says which threads were left behind when a later step stalls or the watchdog fires.
void daemon_status_file_shutdown_gave_up(const char *services, const char *threads) {
    daemon_status_file_session_status_writer_enter();
    dsf_acquire(session_status);

    // cap each give-up, so a long early one cannot crowd out the later ones; mark any cut with "..."
    char entry[160];
    if(!services) services = "";
    if(!threads) threads = "";
    snprintfz(entry, sizeof(entry), "[ %s] %s", services, threads);
    if(strlen(services) + strlen(threads) + 4 >= sizeof(entry))
        memcpy(&entry[sizeof(entry) - 4], "...", 4);

    char *dst = session_status.shutdown.abandoned;
    size_t size = sizeof(session_status.shutdown.abandoned);
    size_t used = strlen(dst);
    // appends keep the last 3 bytes free (used <= size - 4), so the "..." for a dropped give-up always fits
    if(used + 2 + strlen(entry) < size - 3)
        snprintfz(&dst[used], size - used, "%s%s", used ? "; " : "", entry);
    else if(used < 3 || strcmp(&dst[used - 3], "...") != 0)
        memcpy(&dst[used], "...", 4);

    dsf_release(session_status);
    daemon_status_file_session_status_writer_leave();
}

// Zero for a crash, a fatal, a watchdog abort (it never reaches the watcher's final save), or a file
// written by an agent that did not record it.
usec_t daemon_status_file_last_shutdown_duration_ut(void) {
    if(last_session_status.status != DAEMON_STATUS_EXITED || daemon_status_file_has_last_crashed(&last_session_status))
        return 0;

    return last_session_status.timings.exit_ut;
}

// --------------------------------------------------------------------------------------------------------------------
// startup and shutdown steps

void daemon_status_file_startup_step(const char *step) {
    if(session_status.fatal.filename[0])
        // we have a fatal logged
        return;

    daemon_status_file_session_status_writer_enter();

    if(step != NULL)
        safecpy(session_status.fatal.function, step);
    else
        session_status.fatal.function[0] = '\0';

    daemon_status_file_publish_fatal_snapshot(&session_status);
    daemon_status_file_session_status_writer_leave();

    daemon_status_file_update_status(DAEMON_STATUS_INITIALIZING);
}

// --------------------------------------------------------------------------------------------------------------------
// public API to get values

const char *daemon_status_file_get_install_type(void) {
    return session_status.install_type;
}

const char *daemon_status_file_get_architecture(void) {
    return session_status.architecture;
}

const char *daemon_status_file_get_virtualization(void) {
    return session_status.virtualization;
}

const char *daemon_status_file_get_container(void) {
    return session_status.container;
}

const char *daemon_status_file_get_os_name(void) {
    return session_status.os_name;
}

const char *daemon_status_file_get_os_version(void) {
    return session_status.os_version;
}

const char *daemon_status_file_get_os_id(void) {
    return session_status.os_id;
}

const char *daemon_status_file_get_os_id_like(void) {
    return session_status.os_id_like;
}

const char *daemon_status_file_get_cloud_provider_type(void) {
    return session_status.cloud_provider_type;
}

const char *daemon_status_file_get_cloud_instance_type(void) {
    return session_status.cloud_instance_type;
}

const char *daemon_status_file_get_cloud_instance_region(void) {
    return session_status.cloud_instance_region;
}

const char *daemon_status_file_get_timezone(void) {
    return session_status.timezone;
}

const char *daemon_status_file_get_fatal_filename(void) {
    static __thread char filename[sizeof(fatal_snapshot.filename)];
    return fatal_snapshot_load_string(fatal_snapshot.filename, filename, sizeof(filename));
}

const char *daemon_status_file_get_fatal_function(void) {
    static __thread char function[sizeof(fatal_snapshot.function)];
    return fatal_snapshot_load_string(fatal_snapshot.function, function, sizeof(function));
}

const char *daemon_status_file_get_fatal_message(void) {
    static __thread char message[sizeof(fatal_snapshot.message)];
    return fatal_snapshot_load_string(fatal_snapshot.message, message, sizeof(message));
}

const char *daemon_status_file_get_fatal_errno(void) {
    static __thread char errno_str[sizeof(fatal_snapshot.errno_str)];
    return fatal_snapshot_load_string(fatal_snapshot.errno_str, errno_str, sizeof(errno_str));
}

const char *daemon_status_file_get_fatal_stack_trace(void) {
    static __thread char stack_trace[sizeof(fatal_snapshot.stack_trace)];
    return fatal_snapshot_load_string(fatal_snapshot.stack_trace, stack_trace, sizeof(stack_trace));
}

const char *daemon_status_file_get_stack_trace_backend(void) {
    return session_status.stack_traces;
}

const char *daemon_status_file_get_fatal_thread(void) {
    static __thread char thread[sizeof(fatal_snapshot.thread)];
    return fatal_snapshot_load_string(fatal_snapshot.thread, thread, sizeof(thread));
}

const char *daemon_status_file_get_sys_vendor(void) {
    return session_status.product.vendor;
}

const char *daemon_status_file_get_product_id(void) {
    return session_status.product.id;
}

const char *daemon_status_file_get_product_name(void) {
    return session_status.product.name;
}

const char *daemon_status_file_get_product_type(void) {
    return session_status.product.type;
}

pid_t daemon_status_file_get_fatal_thread_id(void) {
    return __atomic_load_n(&fatal_snapshot.thread_id, __ATOMIC_ACQUIRE);
}

long daemon_status_file_get_fatal_line(void) {
    return __atomic_load_n(&fatal_snapshot.line, __ATOMIC_ACQUIRE);
}

DAEMON_STATUS daemon_status_file_get_status(void) {
    uint32_t state = __atomic_load_n(&session_status_for_signals_state, __ATOMIC_ACQUIRE);
    return (DAEMON_STATUS)(state >> SIGNAL_SNAPSHOT_STATUS_SHIFT);
}

size_t daemon_status_file_get_restarts(void) {
    return session_status.restarts;
}

ssize_t daemon_status_file_get_reliability(void) {
    return session_status.reliability;
}

ND_MACHINE_GUID daemon_status_file_get_host_id(void) {
    return last_session_status.host_id;
}

size_t daemon_status_file_get_fatal_worker_job_id(void) {
    return __atomic_load_n(&fatal_snapshot.worker_job_id, __ATOMIC_ACQUIRE);
}

// --------------------------------------------------------------------------------------------------------------------
// unit tests

#ifdef ENABLE_UNITTESTS
int daemon_status_file_json_unittest(void) {
    int errors = 0;

    for(size_t i = 0; i < 2; i++) {
        bool sentry = (i == 0);

        DAEMON_STATUS_FILE *saved = callocz(1, sizeof(*saved));
        DAEMON_STATUS_FILE *loaded = callocz(1, sizeof(*loaded));

        saved->v = STATUS_FILE_VERSION;
        saved->fatal.sentry = sentry;
        saved->fatal.worker_job_id = 7;
        loaded->fatal.sentry = !sentry; // so that a skipped field is detected for both values

        CLEAN_BUFFER *wb = buffer_create(0, NULL);
        CLEAN_BUFFER *error = buffer_create(0, NULL);
        buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_DEFAULT);
        daemon_status_file_to_json(wb, saved);
        buffer_json_finalize(wb);

        if(json_parse_payload_or_error(wb, error, daemon_status_file_from_json, loaded) != HTTP_RESP_OK) {
            fprintf(stderr, "FAILED: status file JSON did not parse: %s\n", buffer_tostring(error));
            errors++;
        }
        else if(loaded->fatal.worker_job_id != saved->fatal.worker_job_id || loaded->fatal.sentry != sentry) {
            fprintf(stderr, "FAILED: status file fatal.sentry: saved %s, loaded %s (worker_job_id %u)\n",
                    sentry ? "true" : "false", loaded->fatal.sentry ? "true" : "false", loaded->fatal.worker_job_id);
            errors++;
        }

        freez(saved);
        freez(loaded);
    }

    if(!errors)
        fprintf(stderr, "Status file JSON round trip passed.\n");

    return errors;
}
#endif
