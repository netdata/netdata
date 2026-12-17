// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"
#include "libnetdata/sanitizers/chart_id_and_name.h"

#define _COMMON_PLUGIN_NAME PLUGIN_WINDOWS_NAME
#define _COMMON_PLUGIN_MODULE_NAME "PerflibStorage"
#define CONFIG_SECTION_PERFLIB_STORAGE "plugin:windows:PerflibStorage"
#ifndef IO_REPARSE_TAG_CSV
#define IO_REPARSE_TAG_CSV ((DWORD)0x80000009UL)
#endif
#include "../common-contexts/common-contexts.h"
#include "libnetdata/os/windows-wmi/windows-wmi.h"

struct logical_disk {
    usec_t last_collected;
    bool collected_metadata;
    bool mount_point_source;
    usec_t metadata_retry_after;
    usec_t space_failed_since;

    UINT DriveType;
    DWORD SerialNumber;
    ULONG divisor;
    ULONG chart_divisor; // the divisor the dimensions were created with
    bool readonly;
    bool readonly_known;

    STRING *filesystem;

    RRDSET *st_disk_space;
    RRDDIM *rd_disk_space_used;
    RRDDIM *rd_disk_space_free;

    COUNTER_DATA percentDiskFree;
    // COUNTER_DATA freeMegabytes;
};

struct physical_disk {
    usec_t last_collected;
    bool collected_metadata;

    // model and device_id come from the WMI worker (see disk_wmi)
    bool wmi_pending;         // not resolved yet
    bool charts_ready;        // charts may be created: resolved, or the wait for it expired
    uint64_t wmi_seq;         // the probe this disk waits for; 0 = none requested
    usec_t first_seen_ut;
    usec_t wmi_retry_after_ut;
    usec_t wmi_retry_every_ut;  // doubles after each miss, up to DISK_WMI_RETRY_MAX_UT
    uint64_t wmi_checked_seq;   // the newest probe result this disk was looked up in; 0 until its first probe

    STRING *device;
    STRING *mount_point;
    STRING *model;
    STRING *device_id;

    ND_DISK_IO disk_io;
    // COUNTER_DATA diskBytesPerSec;
    COUNTER_DATA diskReadBytesPerSec;
    COUNTER_DATA diskWriteBytesPerSec;

    ND_DISK_OPS disk_ops;
    // COUNTER_DATA diskTransfersPerSec;
    COUNTER_DATA diskReadsPerSec;
    COUNTER_DATA diskWritesPerSec;

    ND_DISK_UTIL disk_util;
    COUNTER_DATA percentIdleTime;

    ND_DISK_BUSY disk_busy;
    COUNTER_DATA percentDiskTime;

    ND_DISK_IOTIME disk_iotime;
    COUNTER_DATA percentDiskReadTime;
    COUNTER_DATA percentDiskWriteTime;

    ND_DISK_QOPS disk_qops;
    COUNTER_DATA currentDiskQueueLength;
    // COUNTER_DATA averageDiskQueueLength;
    // COUNTER_DATA averageDiskReadQueueLength;
    // COUNTER_DATA averageDiskWriteQueueLength;

    ND_DISK_AWAIT disk_await;
    COUNTER_DATA averageDiskSecondsPerRead;
    COUNTER_DATA averageDiskSecondsPerWrite;

    ND_DISK_SVCTM disk_svctm;
    COUNTER_DATA averageDiskSecondsPerTransfer;

    ND_DISK_AVGSZ disk_avgsz;
    //COUNTER_DATA averageDiskBytesPerTransfer;
    COUNTER_DATA averageDiskBytesPerRead;
    COUNTER_DATA averageDiskBytesPerWrite;

    COUNTER_DATA splitIoPerSec;
    RRDSET *st_split;
    RRDDIM *rd_split;
};

struct physical_disk system_physical_total = {
    .collected_metadata = true,
};

static void
dict_logical_disk_insert_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct logical_disk *d = value;

    d->percentDiskFree.key = "% Free Space";
    // d->freeMegabytes.key = "Free Megabytes";
}

static void logical_disk_cleanup(struct logical_disk *d)
{
    string_freez(d->filesystem);
    d->filesystem = NULL;

    d->collected_metadata = false;
    d->mount_point_source = false;
    d->metadata_retry_after = 0;
    d->space_failed_since = 0;
    d->readonly = false;
    d->readonly_known = false;
    d->DriveType = 0;
    d->SerialNumber = 0;

    rrdset_is_obsolete___safe_from_collector_thread(d->st_disk_space);
    d->st_disk_space = NULL;
}

static void physical_disk_initialize(struct physical_disk *d)
{
    d->percentIdleTime.key = "% Idle Time";
    d->percentDiskTime.key = "% Disk Time";
    d->percentDiskReadTime.key = "% Disk Read Time";
    d->percentDiskWriteTime.key = "% Disk Write Time";
    d->currentDiskQueueLength.key = "Current Disk Queue Length";
    // d->averageDiskQueueLength.key = "Avg. Disk Queue Length";
    // d->averageDiskReadQueueLength.key = "Avg. Disk Read Queue Length";
    // d->averageDiskWriteQueueLength.key = "Avg. Disk Write Queue Length";
    d->averageDiskSecondsPerTransfer.key = "Avg. Disk sec/Transfer";
    d->averageDiskSecondsPerRead.key = "Avg. Disk sec/Read";
    d->averageDiskSecondsPerWrite.key = "Avg. Disk sec/Write";
    // d->diskTransfersPerSec.key = "Disk Transfers/sec";
    d->diskReadsPerSec.key = "Disk Reads/sec";
    d->diskWritesPerSec.key = "Disk Writes/sec";
    // d->diskBytesPerSec.key = "Disk Bytes/sec";
    d->diskReadBytesPerSec.key = "Disk Read Bytes/sec";
    d->diskWriteBytesPerSec.key = "Disk Write Bytes/sec";
    // d->averageDiskBytesPerTransfer.key = "Avg. Disk Bytes/Transfer";
    d->averageDiskBytesPerRead.key = "Avg. Disk Bytes/Read";
    d->averageDiskBytesPerWrite.key = "Avg. Disk Bytes/Write";
    d->splitIoPerSec.key = "Split IO/Sec";
}

static void physical_disk_cleanup(struct physical_disk *d)
{
    string_freez(d->device);
    d->device = NULL;
    string_freez(d->mount_point);
    d->mount_point = NULL;
    string_freez(d->model);
    d->model = NULL;
    string_freez(d->device_id);
    d->device_id = NULL;

    d->collected_metadata = false;
    d->wmi_pending = false;
    d->charts_ready = false;
    d->wmi_seq = 0;
    d->first_seen_ut = 0;
    d->wmi_retry_after_ut = 0;
    d->wmi_retry_every_ut = 0;
    d->wmi_checked_seq = 0;

    rrdset_is_obsolete___safe_from_collector_thread(d->disk_io.st_io);
    rrdset_is_obsolete___safe_from_collector_thread(d->disk_ops.st_ops);
    rrdset_is_obsolete___safe_from_collector_thread(d->disk_util.st_util);
    rrdset_is_obsolete___safe_from_collector_thread(d->disk_busy.st_busy);
    rrdset_is_obsolete___safe_from_collector_thread(d->disk_iotime.st_iotime);
    rrdset_is_obsolete___safe_from_collector_thread(d->disk_qops.st_qops);
    rrdset_is_obsolete___safe_from_collector_thread(d->disk_await.st_await);
    rrdset_is_obsolete___safe_from_collector_thread(d->disk_svctm.st_svctm);
    rrdset_is_obsolete___safe_from_collector_thread(d->disk_avgsz.st_avgsz);
    rrdset_is_obsolete___safe_from_collector_thread(d->st_split);
}

static void
dict_physical_disk_insert_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct physical_disk *pd = value;
    physical_disk_initialize(pd);
}

static void dict_logical_disk_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct logical_disk *d = value;
    logical_disk_cleanup(d);
}

static void dict_physical_disk_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct physical_disk *d = value;
    physical_disk_cleanup(d);
}

#define VOLUME_SPACE_WORKER_COUNT 4
#define VOLUME_SPACE_WORKER_SLOT_COUNT (VOLUME_SPACE_WORKER_COUNT * 2)
#define VOLUME_SPACE_QUERY_TIMEOUT_UT (10 * USEC_PER_SEC)
#define MOUNT_POINTS_WORKER_COUNT 2
#define MOUNT_POINTS_WORKER_SLOT_COUNT (MOUNT_POINTS_WORKER_COUNT * 2)
#define ND_MOUNT_PATH_MAX 1024
#define MOUNT_POINTS_QUERY_TIMEOUT_UT (10 * USEC_PER_SEC)
#define VOLUME_SPACE_SHUTDOWN_TIMEOUT_MS 5000

// Win32_DiskDrive metadata (model, device_id) comes from WMI, and ConnectServer() can block for minutes. A worker
// thread owns the WMI connection and runs the probe; the collection loop only posts requests and reads results.
#define MAX_WMI_DRIVES 100
// How long a new disk's charts wait for its metadata, so that they normally start with their labels.
#define DISK_WMI_WAIT_UT (10 * USEC_PER_SEC)
// A disk missing from a probe is retried after 1 minute, then after twice as long each time, up to 1 hour.
#define DISK_WMI_RETRY_MIN_UT (60 * USEC_PER_SEC)
#define DISK_WMI_RETRY_MAX_UT (3600 * USEC_PER_SEC)
#define DISK_WMI_SHUTDOWN_TIMEOUT_UT (5 * USEC_PER_SEC)

static struct {
    netdata_mutex_t mutex;
    netdata_cond_t cond;
    bool initialized;
    ND_THREAD *thread;
    volatile LONG finished;

    // protected by the mutex
    bool stop;
    uint64_t requested_seq;
    uint64_t completed_seq;
    size_t count;
    DiskDriveInfoWMI rows[MAX_WMI_DRIVES];
} disk_wmi;

// Used only by the worker thread; cleanup may cancel a ConnectServer() in flight on it.
static ND_WMI disk_wmi_handle = { 0 };

// Collection-loop state.
static uint64_t disk_wmi_posted_seq = 0;  // the last probe posted to the worker
static uint64_t disk_wmi_wanted_seq = 0;  // the highest probe a disk waits for
static uint64_t disk_wmi_seen_seq = 0;    // the completed probe every disk could read during this pass
static usec_t disk_wmi_start_retry_after_ut = 0;

static void disk_wmi_worker(void *ptr __maybe_unused)
{
    static DiskDriveInfoWMI rows[MAX_WMI_DRIVES];

    // While WMI keeps failing, only the first failure is logged as an error.
    bool failing = false;

    netdata_mutex_lock(&disk_wmi.mutex);
    while (true) {
        while (!disk_wmi.stop && disk_wmi.completed_seq == disk_wmi.requested_seq)
            netdata_cond_wait(&disk_wmi.cond, &disk_wmi.mutex);

        if (disk_wmi.stop)
            break;

        uint64_t seq = disk_wmi.requested_seq;
        netdata_mutex_unlock(&disk_wmi.mutex);

        bool failed;
        size_t count =
            GetDiskDriveInfo(&disk_wmi_handle, rows, _countof(rows), failing ? NDLP_DEBUG : NDLP_ERR, &failed);
        if (failing && !failed) {
            errno_clear();
            nd_log(NDLS_COLLECTORS, NDLP_INFO, "GetDiskDriveInfo() WMI probe succeeded again");
        }
        failing = failed;

        netdata_mutex_lock(&disk_wmi.mutex);
        memcpy(disk_wmi.rows, rows, count * sizeof(*rows));
        disk_wmi.count = count;
        disk_wmi.completed_seq = seq;
    }
    netdata_mutex_unlock(&disk_wmi.mutex);

    // The COM reference the connection holds belongs to this thread.
    nd_wmi_disconnect(&disk_wmi_handle);
    InterlockedExchange(&disk_wmi.finished, 1);
}

static void disk_wmi_init(void)
{
    // A worker that did not stop at the last cleanup still owns this state.
    if (disk_wmi.initialized)
        return;

    netdata_mutex_init(&disk_wmi.mutex);
    netdata_cond_init(&disk_wmi.cond);
    disk_wmi.thread = NULL;
    disk_wmi.finished = 0;
    disk_wmi.stop = false;
    disk_wmi.requested_seq = 0;
    disk_wmi.completed_seq = 0;
    disk_wmi.count = 0;
    memset(&disk_wmi_handle, 0, sizeof(disk_wmi_handle));
    disk_wmi_posted_seq = 0;
    disk_wmi_wanted_seq = 0;
    disk_wmi_seen_seq = 0;
    disk_wmi_start_retry_after_ut = 0;
    disk_wmi.initialized = true;
}

// At the start of a collection pass: remember the completed probe, which every disk can read during the pass.
static void disk_wmi_begin_pass(void)
{
    if (!disk_wmi.initialized)
        return;

    netdata_mutex_lock(&disk_wmi.mutex);
    disk_wmi_seen_seq = disk_wmi.completed_seq;
    netdata_mutex_unlock(&disk_wmi.mutex);
}

// At the end of a collection pass: post the probe disks wait for, unless one is still in flight.
static void disk_wmi_post(usec_t now_ut)
{
    if (!disk_wmi.initialized || disk_wmi_wanted_seq <= disk_wmi_posted_seq)
        return;

    if (!disk_wmi.thread) {
        if (now_ut < disk_wmi_start_retry_after_ut)
            return;

        InterlockedExchange(&disk_wmi.finished, 0);
        disk_wmi.thread = nd_thread_create(
            "WIN[PerflibStorage wmi]",
            NETDATA_THREAD_OPTION_MANUAL_JOIN | NETDATA_THREAD_OPTION_NO_RETRY,
            disk_wmi_worker,
            NULL);
        if (!disk_wmi.thread) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR, "Cannot start the PerflibStorage disk metadata worker; will retry");
            disk_wmi_start_retry_after_ut = now_ut + DISK_WMI_RETRY_MIN_UT;
            return;
        }
    }

    netdata_mutex_lock(&disk_wmi.mutex);
    // A probe that completed during this pass is not overwritten before a whole pass has read it.
    if (disk_wmi.completed_seq == disk_wmi.requested_seq && disk_wmi.completed_seq == disk_wmi_seen_seq) {
        disk_wmi.requested_seq = disk_wmi_wanted_seq;
        disk_wmi_posted_seq = disk_wmi_wanted_seq;
        netdata_cond_signal(&disk_wmi.cond);
    }
    netdata_mutex_unlock(&disk_wmi.mutex);
}

typedef enum {
    DISK_WMI_PENDING,
    DISK_WMI_FOUND,
    DISK_WMI_MISSING,
} DISK_WMI_LOOKUP;

// Looks the disk up in the latest probe result, when that result is at least probe 'seq'; *checked_seq is set to
// the result looked in.
static DISK_WMI_LOOKUP disk_wmi_lookup(uint64_t seq, int index, DiskDriveInfoWMI *out, uint64_t *checked_seq)
{
    DISK_WMI_LOOKUP rc = DISK_WMI_PENDING;

    netdata_mutex_lock(&disk_wmi.mutex);
    if (disk_wmi.completed_seq >= seq) {
        *checked_seq = disk_wmi.completed_seq;
        rc = DISK_WMI_MISSING;
        for (size_t k = 0; k < disk_wmi.count; k++) {
            if (disk_wmi.rows[k].Index != index)
                continue;

            if (disk_wmi.rows[k].Model[0] || disk_wmi.rows[k].DeviceID[0]) {
                *out = disk_wmi.rows[k];
                rc = DISK_WMI_FOUND;
            }
            break;
        }
    }
    netdata_mutex_unlock(&disk_wmi.mutex);

    return rc;
}

// Stops the worker; false when it did not exit in time (its state is then left intact).
static bool disk_wmi_stop(void)
{
    if (!disk_wmi.initialized)
        return true;

    if (disk_wmi.thread) {
        netdata_mutex_lock(&disk_wmi.mutex);
        disk_wmi.stop = true;
        netdata_cond_signal(&disk_wmi.cond);
        netdata_mutex_unlock(&disk_wmi.mutex);

        // Aborts a ConnectServer() in flight; a query or enumeration in flight ends within its own limits.
        // The cancellation and the wait share one deadline.
        usec_t started_ut = now_monotonic_usec();
        nd_wmi_cancel(&disk_wmi_handle, DISK_WMI_SHUTDOWN_TIMEOUT_UT);

        while (!InterlockedCompareExchange(&disk_wmi.finished, 1, 1) &&
               now_monotonic_usec() - started_ut < DISK_WMI_SHUTDOWN_TIMEOUT_UT)
            Sleep(10);

        if (!InterlockedCompareExchange(&disk_wmi.finished, 1, 1)) {
            errno_clear();
            nd_log(
                NDLS_COLLECTORS,
                NDLP_ERR,
                "PerflibStorage disk metadata worker did not stop within %llu seconds; leaving its state intact",
                (unsigned long long)(DISK_WMI_SHUTDOWN_TIMEOUT_UT / USEC_PER_SEC));
            return false;
        }

        nd_thread_join(disk_wmi.thread);
        disk_wmi.thread = NULL;
    }

    netdata_cond_destroy(&disk_wmi.cond);
    netdata_mutex_destroy(&disk_wmi.mutex);
    disk_wmi.initialized = false;
    return true;
}

static DICTIONARY *logicalDisks = NULL, *physicalDisks = NULL;
static DICTIONARY *mountPoints = NULL, *deviceMountPaths = NULL, *mountPointVolumeIds = NULL;
static DICTIONARY *uncertainMountPoints = NULL;
static DICTIONARY *excludedDeviceNames = NULL;
static usec_t mountPointsRefreshedUT = 0;
static bool mountPointsEvictionSafe = false;
static bool mountPointsPrimed = false;
static bool deviceMappingIncomplete = false;
static bool mountPointsDiscoveryWarningActive = false;
static usec_t volume_space_last_cancel_log_ut = 0;
static usec_t volume_space_last_timeout_log_ut = 0;
static bool volume_space_pool_warning_active = false;
static SIMPLE_PATTERN *excluded_logical_disk_paths = NULL;

struct volume_space_result {
    uint64_t generation;
    bool success;
    uint64_t total_bytes;
    uint64_t free_bytes;
    bool metadata_attempted;
    bool metadata_success;
    UINT drive_type;
    DWORD serial_number;
    bool readonly;
    bool readonly_known;
    char filesystem[128];
};

struct volume_space_request {
    bool metadata;
};

static netdata_mutex_t volume_space_mutex;
static bool volume_space_mutex_initialized = false;
static netdata_cond_t volume_space_cond;
static DICTIONARY *volume_space_request = NULL;
static DICTIONARY *volume_space_results = NULL;
static bool volume_space_worker_stop = false;
static bool mount_points_worker_stop = false;
static bool volume_space_worker_metadata[VOLUME_SPACE_WORKER_SLOT_COUNT] = {0};
static uint64_t volume_space_worker_generation[VOLUME_SPACE_WORKER_SLOT_COUNT] = {0};
static char volume_space_worker_target[VOLUME_SPACE_WORKER_SLOT_COUNT][ND_MOUNT_PATH_MAX] = {{0}};
static DICTIONARY *volume_space_inflight = NULL;
static DICTIONARY *volume_space_latest_generation = NULL;
static uint64_t volume_space_next_generation = 0;
struct mount_points_snapshot;
static struct mount_points_snapshot *mount_points_worker_results[MOUNT_POINTS_WORKER_SLOT_COUNT] = {0};
static uint64_t mount_points_worker_result_generation[MOUNT_POINTS_WORKER_SLOT_COUNT] = {0};
static size_t mount_points_pending_requests = 0;
static uint64_t mount_points_next_generation = 0;
static uint64_t mount_points_published_generation = 0;
static bool storage_initialized = false;
static DICTIONARY *volume_space_cycle_results = NULL;
static DICTIONARY *volume_space_extra_targets = NULL;

static inline bool logical_disk_is_excluded(const char *mount_point)
{
    return (excluded_logical_disk_paths && simple_pattern_matches(excluded_logical_disk_paths, mount_point)) ||
           (excludedDeviceNames && dictionary_get(excludedDeviceNames, mount_point) != NULL);
}

static inline bool logical_disk_is_excluded_from(const char *mount_point, DICTIONARY *excluded_devices)
{
    return (excluded_logical_disk_paths && simple_pattern_matches(excluded_logical_disk_paths, mount_point)) ||
           (excluded_devices && dictionary_get(excluded_devices, mount_point) != NULL);
}

static bool volume_space_target_inflight(const char *name)
{
    const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(volume_space_inflight, name);
    if (!item)
        return false;

    dictionary_acquired_item_release(volume_space_inflight, item);
    return true;
}

static void volume_space_worker(void *ptr);
static void volume_space_publish_result_locked(const char *name, struct volume_space_result *value);
static void volume_space_cancel_expired(void);
static void mount_points_worker(void *ptr);
static void mount_points_cancel_expired(void);
static void mount_points_collect_results(void);
static bool mount_points_contains(DICTIONARY *paths, const char *name);
static bool uncertain_mount_point_active(const char *name, usec_t now_ut);
static STRING *getFileSystemType(struct logical_disk *d, const char *diskName);
static bool logical_disk_metadata_due(const struct logical_disk *d, usec_t now_ut);

static void uncertain_mount_point_add(DICTIONARY *paths, const char *name, usec_t now_ut)
{
    if (!paths || !name || !*name)
        return;

    if (!dictionary_get(paths, name))
        dictionary_set(paths, name, &now_ut, sizeof(now_ut));
}

// --------------------------------------------------------------------------------------------------------------------
// cancellable worker pools
//
// The volume-space and discovery pools run blocking Windows calls on worker threads. When a slot's call outlives the
// pool timeout, the pool tries to cancel it with CancelSynchronousIo() and retires (quarantines) the slot: a spare
// slot, when there is one and its thread starts, takes over, and the retired thread leaves once its call returns.
// While slots are in use: only the collection thread starts, reclaims and joins them and writes 'thread' and
// 'retired', so it may read them without the mutex; workers read 'retired' under the mutex; 'finished' is accessed
// with Interlocked operations; 'pool' is set once by the reset; every other slot field is protected by the mutex.

#define STORAGE_WORKER_POOL_MAX_SLOTS 8

struct storage_worker_pool;

struct storage_worker_slot {
    struct storage_worker_pool *pool;
    ND_THREAD *thread;
    HANDLE handle;           // the worker's own thread handle, for CancelSynchronousIo()
    volatile LONG finished;  // set by the worker as its last action
    bool busy;
    bool retired;
    bool cancel_requested;
    usec_t started_ut;
};

struct storage_worker_pool {
    const char *kind;         // in log messages
    const char *thread_tag;
    const char *worker_name;  // worker utilization name, NULL for none
    void (*worker)(void *ptr); // ptr is the slot index
    size_t workers;           // the configured width
    size_t slot_count;        // workers, plus room for the replacements of retired slots
    usec_t timeout_ut;
    netdata_mutex_t *mutex;
    usec_t (*now_ut)(void);
    BOOL (WINAPI *cancel_io)(HANDLE thread); // CancelSynchronousIo()
    struct storage_worker_slot *slots;

    // Optional hooks, called with the mutex held.
    bool (*can_reclaim_locked)(size_t slot);             // a finished retired slot is joined only when true
    void (*reclaimed_locked)(size_t slot);               // the retired slot was joined
    void (*expired_locked)(size_t slot, usec_t now_ut);  // the slot timed out, before its I/O is cancelled
    void (*replacement_reserved_locked)(void);           // a free slot was reserved to replace a timed-out one
    void (*replacement_failed_locked)(void);             // that replacement could not be started
};

static usec_t storage_worker_now_ut(void)
{
    return now_monotonic_usec();
}

static void storage_worker_pool_reset(struct storage_worker_pool *pool)
{
    for (size_t i = 0; i < pool->slot_count; i++) {
        struct storage_worker_slot *slot = &pool->slots[i];
        memset(slot, 0, sizeof(*slot));
        slot->pool = pool;
    }
}

static void storage_worker_cancel_io(void *data)
{
    struct storage_worker_slot *slot = data;

    netdata_mutex_lock(slot->pool->mutex);
    HANDLE handle = slot->handle;
    if (handle)
        slot->pool->cancel_io(handle);
    netdata_mutex_unlock(slot->pool->mutex);
}

static bool storage_worker_pool_start(struct storage_worker_pool *pool, size_t i)
{
    if (i >= pool->slot_count)
        return false;

    struct storage_worker_slot *slot = &pool->slots[i];
    InterlockedExchange(&slot->finished, 0);
    slot->retired = false;
    slot->thread =
        nd_thread_create(pool->thread_tag, NETDATA_THREAD_OPTION_MANUAL_JOIN, pool->worker, (void *)(uintptr_t)i);
    if (!slot->thread) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "Cannot create PerflibStorage %s worker %zu", pool->kind, i);
        return false;
    }

    return true;
}

// A pool runs with however many workers it got. Stopping the pool because one thread could not
// be created would also disable the workers that started successfully.
static size_t storage_worker_pool_start_initial(struct storage_worker_pool *pool)
{
    size_t created = 0;
    for (size_t i = 0; i < pool->workers; i++) {
        if (storage_worker_pool_start(pool, i))
            created++;
    }
    return created;
}

// Called first by a worker thread: publishes its thread handle for cancellation. Returns the error mode to restore.
static DWORD storage_worker_enter(struct storage_worker_pool *pool, size_t i)
{
    if (pool->worker_name)
        worker_register(pool->worker_name);

    DWORD previous_error_mode = 0;
    SetThreadErrorMode(SEM_FAILCRITICALERRORS, &previous_error_mode);
    HANDLE worker_handle = NULL;
    if (!DuplicateHandle(
            GetCurrentProcess(), GetCurrentThread(), GetCurrentProcess(), &worker_handle, THREAD_ALL_ACCESS, FALSE, 0)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "Cannot duplicate the PerflibStorage %s worker handle", pool->kind);
    }
    netdata_mutex_lock(pool->mutex);
    pool->slots[i].handle = worker_handle;
    netdata_mutex_unlock(pool->mutex);
    nd_thread_register_canceller(storage_worker_cancel_io, &pool->slots[i]);

    return previous_error_mode;
}

// Called last by a worker thread; after it, the worker touches no slot state.
static void storage_worker_exit(struct storage_worker_pool *pool, size_t i, DWORD previous_error_mode)
{
    SetThreadErrorMode(previous_error_mode, NULL);
    if (pool->worker_name)
        worker_unregister();
    InterlockedExchange(&pool->slots[i].finished, 1);
}

// The worker starts a call that the pool may time out. Callers must hold the mutex.
static void storage_worker_begin_locked(struct storage_worker_pool *pool, size_t i)
{
    struct storage_worker_slot *slot = &pool->slots[i];
    slot->busy = true;
    slot->cancel_requested = false;
    slot->started_ut = pool->now_ut();
}

// The worker's call returned. Callers must hold the mutex.
static void storage_worker_end_locked(struct storage_worker_pool *pool, size_t i)
{
    struct storage_worker_slot *slot = &pool->slots[i];
    slot->busy = false;
    slot->started_ut = 0;
}

static bool storage_worker_pool_available(struct storage_worker_pool *pool)
{
    for (size_t i = 0; i < pool->slot_count; i++) {
        if (pool->slots[i].thread && !pool->slots[i].retired)
            return true;
    }
    return false;
}

// A retired worker holds its slot only while its Windows call is still live. Once the thread has
// actually exited - which is the normal outcome whenever CancelSynchronousIo() succeeds - the slot
// must return to the pool. Without this, every timeout permanently shrinks the pool, so a single
// slow volume eventually leaves no worker at all.
static void storage_worker_pool_reclaim_retired(struct storage_worker_pool *pool)
{
    for (size_t i = 0; i < pool->slot_count; i++) {
        struct storage_worker_slot *slot = &pool->slots[i];

        netdata_mutex_lock(pool->mutex);
        bool reclaim = slot->thread && slot->retired && (!pool->can_reclaim_locked || pool->can_reclaim_locked(i)) &&
                       InterlockedCompareExchange(&slot->finished, 1, 1);
        netdata_mutex_unlock(pool->mutex);
        if (!reclaim)
            continue;

        if (nd_thread_join(slot->thread))
            continue;

        netdata_mutex_lock(pool->mutex);
        if (pool->reclaimed_locked)
            pool->reclaimed_locked(i);
        if (slot->handle) {
            CloseHandle(slot->handle);
            slot->handle = NULL;
        }
        slot->thread = NULL;
        slot->retired = false;
        slot->busy = false;
        slot->cancel_requested = false;
        slot->started_ut = 0;
        size_t live = 0;
        for (size_t j = 0; j < pool->slot_count; j++)
            if (pool->slots[j].thread && !pool->slots[j].retired)
                live++;
        netdata_mutex_unlock(pool->mutex);

        // restore the configured width when retirement left the pool short of workers
        if (live < pool->workers)
            storage_worker_pool_start(pool, i);
    }
}

static void storage_worker_pool_cancel_expired(struct storage_worker_pool *pool)
{
    storage_worker_pool_reclaim_retired(pool);
    usec_t now_ut = pool->now_ut();
    size_t replacements[STORAGE_WORKER_POOL_MAX_SLOTS] = {0};
    size_t replacements_count = 0;

    netdata_mutex_lock(pool->mutex);
    for (size_t i = 0; i < pool->slot_count; i++) {
        struct storage_worker_slot *slot = &pool->slots[i];
        if (slot->retired || !slot->busy || !slot->started_ut || now_ut - slot->started_ut < pool->timeout_ut)
            continue;

        slot->cancel_requested = true;
        if (pool->expired_locked)
            pool->expired_locked(i, now_ut);

        HANDLE handle = slot->handle;
        if (handle && !pool->cancel_io(handle))
            nd_log(
                NDLS_COLLECTORS,
                NDLP_WARNING,
                "PerflibStorage could not cancel %s worker %zu (error: %lu); quarantining it",
                pool->kind,
                i,
                GetLastError());

        slot->retired = true;
        for (size_t j = 0; j < pool->slot_count; j++) {
            bool already_reserved = false;
            for (size_t k = 0; k < replacements_count; k++)
                if (replacements[k] == j)
                    already_reserved = true;
            if (!pool->slots[j].thread && !already_reserved) {
                replacements[replacements_count++] = j;
                if (pool->replacement_reserved_locked)
                    pool->replacement_reserved_locked();
                break;
            }
        }
    }
    netdata_mutex_unlock(pool->mutex);

    for (size_t i = 0; i < replacements_count; i++) {
        if (!storage_worker_pool_start(pool, replacements[i]) && pool->replacement_failed_locked) {
            netdata_mutex_lock(pool->mutex);
            pool->replacement_failed_locked();
            netdata_mutex_unlock(pool->mutex);
        }
    }
}

static void storage_worker_pool_signal_cancel(struct storage_worker_pool *pool)
{
    for (size_t i = 0; i < pool->slot_count; i++)
        if (pool->slots[i].thread)
            nd_thread_signal_cancel(pool->slots[i].thread);
}

// Joins every slot; false when a worker did not stop in time, leaving the pool state intact.
static bool storage_worker_pool_join(struct storage_worker_pool *pool)
{
    for (size_t i = 0; i < pool->slot_count; i++) {
        struct storage_worker_slot *slot = &pool->slots[i];
        if (!slot->thread)
            continue;

        netdata_mutex_lock(pool->mutex);
        HANDLE worker_handle = slot->handle;
        netdata_mutex_unlock(pool->mutex);
        DWORD wait_result = worker_handle ?
            WaitForSingleObject(worker_handle, VOLUME_SPACE_SHUTDOWN_TIMEOUT_MS) : WAIT_FAILED;
        if (wait_result == WAIT_TIMEOUT) {
            nd_log(
                NDLS_COLLECTORS,
                NDLP_ERR,
                "PerflibStorage %s worker %zu did not stop within %u seconds; leaving its state intact",
                pool->kind,
                i,
                VOLUME_SPACE_SHUTDOWN_TIMEOUT_MS / 1000);
            return false;
        }

        if (wait_result == WAIT_FAILED && !InterlockedCompareExchange(&slot->finished, 1, 1)) {
            nd_log(
                NDLS_COLLECTORS,
                NDLP_ERR,
                "Cannot wait for the PerflibStorage %s worker %zu; retaining its state",
                pool->kind,
                i);
            return false;
        }

        int join_result = nd_thread_join(slot->thread);
        if (join_result) {
            nd_log(
                NDLS_COLLECTORS,
                NDLP_ERR,
                "Cannot join the PerflibStorage %s worker %zu (error: %d)",
                pool->kind,
                i,
                join_result);

            usec_t retry_started_ut = now_monotonic_usec();
            while (!InterlockedCompareExchange(&slot->finished, 1, 1) &&
                   now_monotonic_usec() - retry_started_ut < VOLUME_SPACE_SHUTDOWN_TIMEOUT_MS * USEC_PER_MS) {
                Sleep(1);
            }

            if (!InterlockedCompareExchange(&slot->finished, 1, 1)) {
                nd_log(
                    NDLS_COLLECTORS,
                    NDLP_ERR,
                    "PerflibStorage %s worker %zu is still running; retaining its state",
                    pool->kind,
                    i);
                return false;
            }
        }

        netdata_mutex_lock(pool->mutex);
        if (slot->handle) {
            CloseHandle(slot->handle);
            slot->handle = NULL;
        }
        netdata_mutex_unlock(pool->mutex);
        slot->thread = NULL;
    }

    return true;
}

// The volume-space pool: a timed-out query publishes a failure result at once, and a reclaimed slot re-queues the
// target it still owned, since its late result did not complete the request.

static void volume_space_expired_locked(size_t i, usec_t now_ut)
{
    struct volume_space_result timeout_result = {
        .generation = volume_space_worker_generation[i],
        .success = false,
    };
    volume_space_publish_result_locked(volume_space_worker_target[i], &timeout_result);

    if (!volume_space_last_timeout_log_ut ||
        now_ut - volume_space_last_timeout_log_ut >= 60 * USEC_PER_SEC) {
        volume_space_last_timeout_log_ut = now_ut;
        nd_log(
            NDLS_COLLECTORS,
            NDLP_WARNING,
            "PerflibStorage volume-space query timed out for '%s'; published a failure result",
            volume_space_worker_target[i]);
    }
}

static void volume_space_reclaimed_locked(size_t i)
{
    if (volume_space_worker_target[i][0]) {
        size_t owner = i + 1;
        size_t *current_owner = dictionary_get(volume_space_inflight, volume_space_worker_target[i]);
        if (current_owner && *current_owner == owner) {
            struct volume_space_request request_value = { .metadata = volume_space_worker_metadata[i] };
            dictionary_del(volume_space_inflight, volume_space_worker_target[i]);
            if (!volume_space_request)
                volume_space_request = dictionary_create_advanced(
                    DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct volume_space_request));
            dictionary_set(volume_space_request, volume_space_worker_target[i], &request_value, sizeof(request_value));
        }
    }
    volume_space_worker_target[i][0] = '\0';
    volume_space_worker_metadata[i] = false;
    volume_space_worker_generation[i] = 0;
}

static struct storage_worker_slot volume_space_slots[VOLUME_SPACE_WORKER_SLOT_COUNT];
static struct storage_worker_pool volume_space_pool = {
    .kind = "volume-space",
    .thread_tag = "WIN[PerflibStorage space]",
    .worker_name = "WIN_PERFLIB_STORAGE_SPACE",
    .worker = volume_space_worker,
    .workers = VOLUME_SPACE_WORKER_COUNT,
    .slot_count = VOLUME_SPACE_WORKER_SLOT_COUNT,
    .timeout_ut = VOLUME_SPACE_QUERY_TIMEOUT_UT,
    .mutex = &volume_space_mutex,
    .now_ut = storage_worker_now_ut,
    .cancel_io = CancelSynchronousIo,
    .slots = volume_space_slots,
    .reclaimed_locked = volume_space_reclaimed_locked,
    .expired_locked = volume_space_expired_locked,
};

// The discovery pool: a retired slot keeps its snapshot until the collection loop takes it, and a timed-out scan is
// retried by the replacement.

static bool mount_points_can_reclaim_locked(size_t i)
{
    return !mount_points_worker_results[i];
}

static void mount_points_replacement_reserved_locked(void)
{
    mount_points_pending_requests++;
}

static void mount_points_replacement_failed_locked(void)
{
    if (mount_points_pending_requests)
        mount_points_pending_requests--;
}

static struct storage_worker_slot mount_points_slots[MOUNT_POINTS_WORKER_SLOT_COUNT];
static struct storage_worker_pool mount_points_pool = {
    .kind = "discovery",
    .thread_tag = "WIN[PerflibStorage discovery]",
    .worker_name = "WIN_PERFLIB_STORAGE_DISCOVERY",
    .worker = mount_points_worker,
    .workers = MOUNT_POINTS_WORKER_COUNT,
    .slot_count = MOUNT_POINTS_WORKER_SLOT_COUNT,
    .timeout_ut = MOUNT_POINTS_QUERY_TIMEOUT_UT,
    .mutex = &volume_space_mutex,
    .now_ut = storage_worker_now_ut,
    .cancel_io = CancelSynchronousIo,
    .slots = mount_points_slots,
    .can_reclaim_locked = mount_points_can_reclaim_locked,
    .replacement_reserved_locked = mount_points_replacement_reserved_locked,
    .replacement_failed_locked = mount_points_replacement_failed_locked,
};

_Static_assert(VOLUME_SPACE_WORKER_SLOT_COUNT <= STORAGE_WORKER_POOL_MAX_SLOTS, "volume-space pool too wide");
_Static_assert(MOUNT_POINTS_WORKER_SLOT_COUNT <= STORAGE_WORKER_POOL_MAX_SLOTS, "discovery pool too wide");

static void initialize(void)
{
    physical_disk_initialize(&system_physical_total);

    excluded_logical_disk_paths = simple_pattern_create(
        inicfg_get(&netdata_config, CONFIG_SECTION_PERFLIB_STORAGE, "exclude space metrics on paths", ""),
        NULL,
        SIMPLE_PATTERN_EXACT,
        false);

    logicalDisks = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct logical_disk));

    dictionary_register_insert_callback(logicalDisks, dict_logical_disk_insert_cb, NULL);
    dictionary_register_delete_callback(logicalDisks, dict_logical_disk_delete_cb, NULL);

    physicalDisks = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct physical_disk));

    dictionary_register_insert_callback(physicalDisks, dict_physical_disk_insert_cb, NULL);
    dictionary_register_delete_callback(physicalDisks, dict_physical_disk_delete_cb, NULL);

    mountPoints = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    deviceMountPaths = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    mountPointVolumeIds = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    uncertainMountPoints = dictionary_create_advanced(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_FIXED_SIZE, NULL, sizeof(usec_t));
    excludedDeviceNames = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    mountPointsRefreshedUT = 0;
    mountPointsEvictionSafe = false;
    mountPointsPrimed = false;
    deviceMappingIncomplete = false;
    volume_space_last_cancel_log_ut = 0;
    volume_space_last_timeout_log_ut = 0;
    volume_space_pool_warning_active = false;
    mountPointsDiscoveryWarningActive = false;

    disk_wmi_init();

    netdata_mutex_init(&volume_space_mutex);
    volume_space_mutex_initialized = true;
    netdata_cond_init(&volume_space_cond);
    volume_space_worker_stop = false;
    mount_points_worker_stop = false;
    volume_space_inflight = dictionary_create_advanced(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_FIXED_SIZE, NULL, sizeof(size_t));
    volume_space_latest_generation = dictionary_create_advanced(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_FIXED_SIZE, NULL, sizeof(uint64_t));
    storage_worker_pool_reset(&volume_space_pool);
    memset(volume_space_worker_metadata, 0, sizeof(volume_space_worker_metadata));
    memset(volume_space_worker_generation, 0, sizeof(volume_space_worker_generation));
    memset(volume_space_worker_target, 0, sizeof(volume_space_worker_target));
    volume_space_next_generation = 0;
    if (!storage_worker_pool_start_initial(&volume_space_pool))
        volume_space_worker_stop = true;
    if (volume_space_worker_stop) {
        netdata_mutex_lock(&volume_space_mutex);
        netdata_cond_broadcast(&volume_space_cond);
        netdata_mutex_unlock(&volume_space_mutex);
    }

    storage_worker_pool_reset(&mount_points_pool);
    memset(mount_points_worker_results, 0, sizeof(mount_points_worker_results));
    memset(mount_points_worker_result_generation, 0, sizeof(mount_points_worker_result_generation));
    mount_points_pending_requests = 0;
    mount_points_next_generation = 0;
    mount_points_published_generation = 0;
    if (!storage_worker_pool_start_initial(&mount_points_pool))
        mount_points_worker_stop = true;
    if (mount_points_worker_stop) {
        netdata_mutex_lock(&volume_space_mutex);
        netdata_cond_broadcast(&volume_space_cond);
        netdata_mutex_unlock(&volume_space_mutex);
    }
    storage_initialized = true;
}

// --------------------------------------------------------------------------------------------------------------------
// mount point registry
//
// The perflib LogicalDisk object cannot enumerate every volume worth reporting. CSVs do not have a
// drive letter or LogicalDisk instance; Windows exposes their stable per-node access path below
// %SystemDrive%\ClusterStorage. Volumes mounted into a folder may also be published by perflib
// under their bare device name (HarddiskVolumeN), which an operator cannot map back to anything.
//
// So we keep our own registry of mount paths, refreshed on an interval, and use it both to resolve
// perflib device names and to publish the volumes perflib never lists.

// Volumes and CSVs do not come and go often; rescanning every collection would be pure syscall cost.
#define MOUNT_POINTS_REFRESH_EVERY_UT (60 * USEC_PER_SEC)
#define METADATA_RETRY_EVERY_UT (60 * USEC_PER_SEC)
#define SPACE_FAILURE_GRACE_UT (3 * MOUNT_POINTS_REFRESH_EVERY_UT)
#define UNCERTAIN_MOUNT_POINT_GRACE_UT (3 * MOUNT_POINTS_REFRESH_EVERY_UT)

// Canonical form of a mount path: no trailing backslash, so "C:\" and "C:" are the same instance.
// path_size bounds the scan so a non-null-terminated buffer cannot run past the end of the array.
static void canonicalize_mount_path(char *path, size_t path_size)
{
    size_t len = strnlen(path, path_size);
    while (len > 1 && path[len - 1] == '\\')
        path[--len] = '\0';
}

static bool mount_path_is_drive_letter(const char *path)
{
    return path && isalpha((uint8_t)path[0]) && path[1] == ':' && path[2] == '\0';
}

static void mount_points_choose_path(char *first_path, size_t first_path_size, const char *path)
{
    bool path_is_drive = mount_path_is_drive_letter(path);
    bool first_is_drive = mount_path_is_drive_letter(first_path);

    if (!*first_path || (path_is_drive && !first_is_drive) ||
        (path_is_drive == first_is_drive && strcasecmp(path, first_path) < 0))
        snprintfz(first_path, first_path_size, "%s", path);
}

static bool mount_points_has_volume_id(DICTIONARY *paths, DICTIONARY *volume_ids, const char *volume_id)
{
    if (!paths || !volume_ids || !volume_id || !*volume_id)
        return false;

    bool found = false;
    void *value;
    dfe_start_read(paths, value)
    {
        const char *known_id = dictionary_get(volume_ids, value_dfe.name);
        if (known_id && !strcmp(known_id, volume_id))
            found = true;
    }
    dfe_done(value);
    return found;
}

static bool volume_id_to_utf8(const wchar_t *volume_guid, char *volume_id, size_t volume_id_size)
{
    bool truncated = false;
    if (utf16_to_utf8(volume_id, volume_id_size, volume_guid, -1, &truncated) <= 0 || truncated)
        return false;

    size_t length = strlen(volume_id);
    while (length && volume_id[length - 1] == '\\')
        volume_id[--length] = '\0';

    return length > 0;
}

static bool volume_id_for_mount_path(const wchar_t *path, char *volume_id, size_t volume_id_size)
{
    wchar_t volume_name[MAX_PATH + 1];
    if (GetVolumeNameForVolumeMountPointW(path, volume_name, _countof(volume_name)))
        return volume_id_to_utf8(volume_name, volume_id, volume_id_size);

    // CSV reparse points are valid discovery entries even when this API cannot resolve them.
    // Do not open the path here: discovery runs on the shared collector thread.
    return false;
}

// Build the Win32 root path used to query a volume:
//   "C:"                      -> "C:\"
//   "C:\ClusterStorage\Volume1" -> "C:\ClusterStorage\Volume1\"
//   "HarddiskVolume7"         -> "\\.\HarddiskVolume7\"
static bool volume_root_path_w(const char *name, wchar_t *dst, size_t dst_count)
{
    if (!name || !*name || !dst || dst_count < 2)
        return false;

    char path[ND_MOUNT_PATH_MAX];
    size_t name_len = strlen(name);
    bool direct_path = (isalpha((uint8_t)name[0]) && name[1] == ':') || name[0] == '\\';
    if ((direct_path && name_len >= sizeof(path)) || (!direct_path && name_len + 4 >= sizeof(path)))
        return false;

    if (direct_path)
        snprintfz(path, sizeof(path), "%s", name);
    else
        snprintfz(path, sizeof(path), "\\\\.\\%s", name);

    size_t len = strnlen(path, sizeof(path));
    if (len && path[len - 1] != '\\' && len + 2 <= sizeof(path)) {
        path[len] = '\\';
        path[len + 1] = '\0';
    }

    bool truncated = false;
    if (any_to_utf16(CP_UTF8, dst, dst_count, path, -1, &truncated) == 0 || truncated)
        return false;

    return true;
}

// Total and free bytes of the volume the given path resolves to. This follows mount points, which
// is what makes CSVs readable: the CSVFS driver answers for C:\ClusterStorage\VolumeN.
static bool volume_space(const char *name, uint64_t *total_bytes, uint64_t *free_bytes)
{
    wchar_t rootPath[ND_MOUNT_PATH_MAX];
    if (!volume_root_path_w(name, rootPath, _countof(rootPath)))
        return false;

    // Description of incompatibilities present in both methods we are using
    // https://devblogs.microsoft.com/oldnewthing/20071101-00/?p=24613
    // We are using the variable that should not be affected by quotas.
    //
    // GetDiskFreeSpaceEx() failing is the only reliable "this volume cannot be read" signal: a CSV
    // mount point is not a drive root, so pre-screening it with GetDriveType() would discard the
    // very volumes this pass exists to collect.
    ULARGE_INTEGER totalAvailableToCaller, totalNumberOfBytes, totalNumberOfFreeBytes;
    if (!GetDiskFreeSpaceExW(rootPath, &totalAvailableToCaller, &totalNumberOfBytes, &totalNumberOfFreeBytes))
        return false;

    *total_bytes = totalNumberOfBytes.QuadPart;
    *free_bytes = totalNumberOfFreeBytes.QuadPart;
    return true;
}

static void volume_space_worker(void *ptr __maybe_unused)
{
    size_t worker_id = (size_t)(uintptr_t)ptr;
    struct storage_worker_slot *slot = &volume_space_pool.slots[worker_id];
    DWORD previous_error_mode = storage_worker_enter(&volume_space_pool, worker_id);

    // Cleanup owns this worker's lifecycle. Registering it with SERVICE_COLLECTORS would allow the daemon's
    // generic shutdown drain to free the ND_THREAD wrapper before the Windows plugin cleanup can join it.
    while (true) {
        char name[ND_MOUNT_PATH_MAX];
        bool metadata = false;
        bool have_target = false;
        netdata_mutex_lock(&volume_space_mutex);
        while (!volume_space_worker_stop && !slot->retired &&
               (!volume_space_request || !dictionary_entries(volume_space_request)))
            netdata_cond_wait(&volume_space_cond, &volume_space_mutex);

        if (!volume_space_worker_stop && !slot->retired && volume_space_request) {
            struct volume_space_request *request_value;
            dfe_start_write(volume_space_request, request_value)
            {
                snprintfz(name, sizeof(name), "%s", request_value_dfe.name);
                metadata = request_value->metadata;
                dictionary_del(volume_space_request, request_value_dfe.name);
                size_t owner = worker_id + 1;
                dictionary_set(volume_space_inflight, name, &owner, sizeof(owner));
                volume_space_worker_generation[worker_id] = ++volume_space_next_generation;
                dictionary_set(
                    volume_space_latest_generation,
                    name,
                    &volume_space_worker_generation[worker_id],
                    sizeof(uint64_t));
                snprintfz(volume_space_worker_target[worker_id], sizeof(volume_space_worker_target[worker_id]), "%s", name);
                volume_space_worker_metadata[worker_id] = metadata;
                have_target = true;
                break;
            }
            dfe_done(request_value);
            if (!dictionary_entries(volume_space_request)) {
                dictionary_destroy(volume_space_request);
                volume_space_request = NULL;
            }
        }
        bool stopping = volume_space_worker_stop;
        bool retired_now = slot->retired;
        netdata_mutex_unlock(&volume_space_mutex);
        if (stopping || retired_now)
            break;
        if (!have_target)
            continue;

        netdata_mutex_lock(&volume_space_mutex);
        storage_worker_begin_locked(&volume_space_pool, worker_id);
        netdata_mutex_unlock(&volume_space_mutex);

        struct volume_space_result value = {0};
        value.generation = volume_space_worker_generation[worker_id];
        value.success = volume_space(name, &value.total_bytes, &value.free_bytes);

        netdata_mutex_lock(&volume_space_mutex);
        bool space_query_cancelled = slot->cancel_requested;
        // re-read: the stop flag captured before the query may have changed while it ran
        stopping = volume_space_worker_stop;
        netdata_mutex_unlock(&volume_space_mutex);
        if (!space_query_cancelled && !stopping && metadata) {
            value.metadata_attempted = true;
            struct logical_disk metadata_disk = {0};
            STRING *filesystem = getFileSystemType(&metadata_disk, name);
            value.drive_type = metadata_disk.DriveType;
            value.readonly = metadata_disk.readonly;
            value.readonly_known = metadata_disk.readonly_known;
            if (filesystem) {
                value.metadata_success = true;
                value.serial_number = metadata_disk.SerialNumber;
                snprintfz(value.filesystem, sizeof(value.filesystem), "%s", string2str(filesystem));
                string_freez(filesystem);
            }
        }

        netdata_mutex_lock(&volume_space_mutex);
        bool cancelled = slot->cancel_requested || volume_space_worker_stop;
        size_t owner = worker_id + 1;
        size_t *current_owner = dictionary_get(volume_space_inflight, name);
        bool result_superseded = current_owner && *current_owner != owner;
        bool retired = slot->retired;
        if (!retired && current_owner && *current_owner == owner)
            dictionary_del(volume_space_inflight, name);
        storage_worker_end_locked(&volume_space_pool, worker_id);
        if (!retired)
            volume_space_worker_target[worker_id][0] = '\0';
        if (stopping) {
            netdata_mutex_unlock(&volume_space_mutex);
            break;
        }
        if (space_query_cancelled) {
            // Cancellation is a deadline event, not proof that the returned value is invalid.
            // Preserve a successful query; volume_space() reports false when the call was actually
            // interrupted, which arms the normal grace-period eviction path.
            // A retired worker still publishes before leaving, otherwise the timeout it just hit
            // would be silent and the volume would gap forever instead of ageing out.
            usec_t now_ut = now_monotonic_usec();
            if (!volume_space_last_cancel_log_ut ||
                now_ut - volume_space_last_cancel_log_ut >= 60 * USEC_PER_SEC) {
                volume_space_last_cancel_log_ut = now_ut;
                nd_log(
                    NDLS_COLLECTORS,
                    NDLP_WARNING,
                    "PerflibStorage space query cancelled for '%s'",
                    name);
            }
        }
        if (cancelled) {
            // Metadata is optional. A cancellation during that lookup must not discard a
            // successful space sample or publish partially updated labels.
            value.metadata_attempted = false;
            value.metadata_success = false;
            value.drive_type = 0;
            value.serial_number = 0;
            value.readonly = false;
            value.readonly_known = false;
            value.filesystem[0] = '\0';
        }
        if (!result_superseded) {
            volume_space_publish_result_locked(name, &value);
        }
        netdata_cond_broadcast(&volume_space_cond);
        netdata_mutex_unlock(&volume_space_mutex);

        // quarantined: the sample above is published, now leave the slot to its replacement
        if (retired)
            break;
    }

    storage_worker_exit(&volume_space_pool, worker_id, previous_error_mode);
}

static void volume_space_cancel_expired(void)
{
    storage_worker_pool_cancel_expired(&volume_space_pool);
}

static void volume_space_add_target(DICTIONARY *request, const char *name, usec_t now_ut)
{
    struct logical_disk *d = dictionary_get(logicalDisks, name);
    struct volume_space_request value = { .metadata = !d || logical_disk_metadata_due(d, now_ut) };
    dictionary_set(request, name, &value, sizeof(value));
}

static void volume_space_submit(DICTIONARY *extra_targets, usec_t now_ut)
{
    DICTIONARY *request = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct volume_space_request));

    bool workers_available = storage_worker_pool_available(&volume_space_pool);
    // Without a live worker no target is queried, so the affected charts gap without a failure result.
    // Report the transition, since the per-timeout warnings stop once every slot is quarantined.
    if (!workers_available) {
        if (!volume_space_pool_warning_active) {
            nd_log(
                NDLS_COLLECTORS,
                NDLP_WARNING,
                "PerflibStorage has no available volume-space worker; volume-space queries are suspended");
            volume_space_pool_warning_active = true;
        }
        dictionary_destroy(request);
        return;
    }
    if (volume_space_pool_warning_active) {
        nd_log(NDLS_COLLECTORS, NDLP_WARNING, "PerflibStorage volume-space workers recovered");
        volume_space_pool_warning_active = false;
    }

    void *value;
    dfe_start_read(mountPoints, value)
    {
        volume_space_add_target(request, value_dfe.name, now_ut);
    }
    dfe_done(value);

    dfe_start_read(extra_targets, value)
    {
        volume_space_add_target(request, value_dfe.name, now_ut);
    }
    dfe_done(value);

    netdata_mutex_lock(&volume_space_mutex);
    if (!volume_space_worker_stop) {
        struct volume_space_request *request_value;

        // Generation state is only needed while a target is current, queued, or still executing.
        // Retired workers keep their target in-flight until they exit, so their late result remains
        // distinguishable without retaining names for volumes that disappeared.
        if (volume_space_latest_generation) {
            uint64_t *generation;
            dfe_start_write(volume_space_latest_generation, generation)
            {
                if (!dictionary_get(request, generation_dfe.name) &&
                    (!volume_space_request || !dictionary_get(volume_space_request, generation_dfe.name)) &&
                    !volume_space_target_inflight(generation_dfe.name))
                    dictionary_del(volume_space_latest_generation, generation_dfe.name);
            }
            dfe_done(generation);
        }

        // a name already being queried must not be queued a second time
        dfe_start_write(request, request_value)
        {
            if (volume_space_target_inflight(request_value_dfe.name))
                dictionary_del(request, request_value_dfe.name);
        }
        dfe_done(request_value);

        if (!volume_space_request) {
            volume_space_request = request;
            request = NULL;
        }
        else {
            // Carry the pending queue across cycles instead of rebuilding it. Workers always take
            // the head, so reinstalling the same fixed order every cycle keeps re-serving the same
            // prefix and never reaches the tail while the head is slow. Entries are deleted when
            // dequeued, so the queue drains and every target is served once per round.
            dfe_start_write(volume_space_request, request_value)
            {
                if (!dictionary_get(request, request_value_dfe.name))
                    dictionary_del(volume_space_request, request_value_dfe.name);
            }
            dfe_done(request_value);

            dfe_start_read(request, request_value)
            {
                struct volume_space_request *pending =
                    dictionary_get(volume_space_request, request_value_dfe.name);
                if (!pending)
                    dictionary_set(
                        volume_space_request, request_value_dfe.name, request_value, sizeof(*request_value));
                else if (request_value->metadata)
                    // metadata that became due must not wait for the next round
                    pending->metadata = true;
            }
            dfe_done(request_value);
        }

        netdata_cond_broadcast(&volume_space_cond);
    }
    netdata_mutex_unlock(&volume_space_mutex);

    dictionary_destroy(request);
}

static DICTIONARY *volume_space_collect_results(void)
{
    netdata_mutex_lock(&volume_space_mutex);
    DICTIONARY *results = volume_space_results;
    volume_space_results = NULL;
    netdata_mutex_unlock(&volume_space_mutex);
    return results;
}

// Publish only the newest result for a target. Callers must hold volume_space_mutex.
static void volume_space_publish_result_locked(const char *name, struct volume_space_result *value)
{
    if (!volume_space_results)
        volume_space_results = dictionary_create_advanced(
            DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct volume_space_result));

    uint64_t *latest = dictionary_get(volume_space_latest_generation, name);
    struct volume_space_result *previous = dictionary_get(volume_space_results, name);
    if (latest && *latest == value->generation && (!previous || previous->generation <= value->generation))
        dictionary_set(volume_space_results, name, value, sizeof(*value));
}

// Register one canonical mount path per volume; prefer a drive letter because PerfLib commonly
// reports that alias, while returning every alias would create duplicate full-capacity charts.
static bool mount_points_add_volume_paths(
    DICTIONARY *paths,
    DICTIONARY *volume_ids,
    DICTIONARY *excluded_devices,
    const wchar_t *volumeGUID,
    char *first_path,
    size_t first_path_size,
    bool *had_path)
{
    wchar_t stack_buf[512];
    wchar_t *buf = stack_buf;
    DWORD buf_count = _countof(stack_buf);
    DWORD needed = 0;

    if (!GetVolumePathNamesForVolumeNameW(volumeGUID, buf, buf_count, &needed)) {
        if (GetLastError() != ERROR_MORE_DATA || !needed)
            return false;

        buf = mallocz((size_t)needed * sizeof(wchar_t));
        buf_count = needed;

        if (!GetVolumePathNamesForVolumeNameW(volumeGUID, buf, buf_count, &needed)) {
            freez(buf);
            return false;
        }
    }

    // the result is a MULTI_SZ: every mount path of the volume, terminated by an empty string
    for (const wchar_t *p = buf; p < buf + buf_count && *p;) {
        // bound the scan so a malformed entry that runs past the buffer cannot be walked off the end
        size_t remaining = (size_t)buf_count - (size_t)(p - buf);
        size_t entry_len = wcsnlen(p, remaining);
        if (entry_len == remaining)
            break;

        // Advance past this entry before the rest of the body runs. Everything below leaves the
        // iteration with continue, and the loop has no increment in its header, so an increment
        // placed after those skips would never run for a skipped entry and the walk would spin on
        // it forever - a hang, not a missed volume.
        const wchar_t *entry = p;
        p += entry_len + 1;

        char path[ND_MOUNT_PATH_MAX];
        bool truncated = false;
        if (!utf16_to_utf8(path, sizeof(path), entry, (int)entry_len, &truncated) || truncated)
            continue;

        canonicalize_mount_path(path, sizeof(path));
        if (!*path)
            continue;

        if (had_path)
            *had_path = true;

        if (logical_disk_is_excluded_from(path, excluded_devices))
            continue;

        if (first_path)
            mount_points_choose_path(first_path, first_path_size, path);
    }

    if (buf != stack_buf)
        freez(buf);

    if (first_path && *first_path)
        dictionary_set(paths, first_path, NULL, 0);

    if (first_path && *first_path && volume_ids) {
        char volume_id[MAX_PATH + 1];
        if (volume_id_to_utf8(volumeGUID, volume_id, sizeof(volume_id)))
            dictionary_set(volume_ids, first_path, volume_id, strlen(volume_id) + 1);
    }

    return true;
}

struct mount_points_scan_status {
    bool started;
    bool complete;
    // True when every undiscovered entry is accounted for by failed_volume_ids.
    bool eviction_safe;
};

static bool mount_points_record_volume_id(DICTIONARY *volume_ids, const wchar_t *volumeGUID)
{
    char volume_id[MAX_PATH + 1];
    if (!volume_id_to_utf8(volumeGUID, volume_id, sizeof(volume_id)))
        return false;

    dictionary_set(volume_ids, volume_id, volume_id, strlen(volume_id) + 1);
    return true;
}

// Map the volume's NT device name (\Device\HarddiskVolumeN) to a mount path, so a perflib instance
// named after the device can be published under a name operators recognize.
static bool mount_points_map_device(
    DICTIONARY *devices, DICTIONARY *excluded_devices, const wchar_t *volumeGUID, const char *mount_path)
{
    // "\\?\Volume{guid}\" -> "Volume{guid}"
    // FindFirstVolumeW() always null-terminates, but bound the scan to the caller's buffer so a
    // future change that passes a different size cannot walk past the end of the array.
    size_t len = wcsnlen(volumeGUID, MAX_PATH + 1);
    if (len < 5 || wcsncmp(volumeGUID, L"\\\\?\\", 4) != 0)
        return false;

    wchar_t name[MAX_PATH + 1];
    size_t name_len = len - 4;
    if (name_len >= _countof(name))
        return false;

    memcpy(name, volumeGUID + 4, name_len * sizeof(wchar_t));
    name[name_len] = L'\0';
    while (name_len && name[name_len - 1] == L'\\')
        name[--name_len] = L'\0';

    wchar_t target[MAX_PATH + 1];
    if (!QueryDosDeviceW(name, target, _countof(target)))
        return false;

    // perflib publishes the leaf of the device name, e.g. "HarddiskVolume7"
    const wchar_t *leaf = wcsrchr(target, L'\\');
    leaf = leaf ? leaf + 1 : target;

    char device[128];
    bool truncated = false;
    if (!utf16_to_utf8(device, sizeof(device), leaf, -1, &truncated) || truncated || !*device)
        return false;

    if (mount_path && *mount_path)
        dictionary_set(devices, device, (void *)mount_path, strlen(mount_path) + 1);
    else if (excluded_devices)
        dictionary_set(excluded_devices, device, device, strlen(device) + 1);

    return true;
}

static bool mount_points_mark_device_excluded(DICTIONARY *excluded_devices, const wchar_t *volumeGUID)
{
    return mount_points_map_device(NULL, excluded_devices, volumeGUID, NULL);
}

// A failed volume is retained by identity, while an enumeration failure with no reliable end boundary
// suppresses eviction because entries after the failure were never inspected.
static struct mount_points_scan_status mount_points_scan_volumes(
    DICTIONARY *paths,
    DICTIONARY *devices,
    DICTIONARY *excluded_devices,
    DICTIONARY *failed_volume_ids,
    DICTIONARY *volume_ids,
    DICTIONARY *uncertain_paths __maybe_unused,
    bool *device_mapping_complete)
{
    wchar_t volumeGUID[MAX_PATH + 1];
    bool complete = true;
    bool eviction_safe = true;

    HANDLE h = FindFirstVolumeW(volumeGUID, _countof(volumeGUID));
    if (h == INVALID_HANDLE_VALUE) {
        nd_log(
            NDLS_COLLECTORS,
            NDLP_DEBUG,
            "FindFirstVolumeW() failed (error: %lu); keeping the previous mount point registry",
            GetLastError());
        return (struct mount_points_scan_status){ .started = false, .complete = false, .eviction_safe = false };
    }

    do {
        char first_path[ND_MOUNT_PATH_MAX] = "";
        bool had_path = false;
        if (!mount_points_add_volume_paths(
                paths, volume_ids, excluded_devices, volumeGUID, first_path, sizeof(first_path), &had_path)) {
            complete = false;
            if (!mount_points_record_volume_id(failed_volume_ids, volumeGUID))
                eviction_safe = false;
            continue;
        }

        // a volume with no mount path is not reachable, so there is nothing to name it after
        if (*first_path) {
            if (!mount_points_map_device(devices, excluded_devices, volumeGUID, first_path)) {
                // The device alias is unknown, so the perflib instance cannot be recognised as this
                // same volume. Keep charting the mount path and suppress the unresolved bare device
                // instead: dropping the path here leaves a first-time volume with no chart at all.
                if (device_mapping_complete)
                    *device_mapping_complete = false;
            }
        }
        else if (had_path && !mount_points_mark_device_excluded(excluded_devices, volumeGUID) &&
                 device_mapping_complete)
            *device_mapping_complete = false;

    } while (FindNextVolumeW(h, volumeGUID, _countof(volumeGUID)));

    // capture before FindVolumeClose(), which overwrites the thread's last error
    DWORD err = GetLastError();
    FindVolumeClose(h);

    // anything other than a clean end of enumeration means the snapshot is incomplete; accepting it
    // would evict the volumes we never reached
    if (err != ERROR_NO_MORE_FILES) {
        nd_log(
            NDLS_COLLECTORS,
            NDLP_DEBUG,
            "FindNextVolumeW() failed (error: %lu); keeping the previous mount point registry",
            err);
        eviction_safe = false;
    }

    return (struct mount_points_scan_status){ .started = true, .complete = complete, .eviction_safe = eviction_safe };
}

// Cluster Shared Volumes have their stable per-node access paths below %SystemDrive%\ClusterStorage.
// Scan that directory in addition to regular volume mount points, which need not enumerate CSVs.
// A host with no \ClusterStorage directory is the
// normal non-cluster case and counts as a successful scan that found no CSVs - treating it as a
// failure would freeze the registry permanently on every non-cluster Windows host.
static struct mount_points_scan_status mount_points_scan_cluster_storage(
    DICTIONARY *paths,
    DICTIONARY *excluded_devices,
    DICTIONARY *volume_ids,
    DICTIONARY *uncertain_paths,
    bool *device_mapping_complete __maybe_unused)
{
    wchar_t windir[MAX_PATH + 1];
    UINT len = GetSystemWindowsDirectoryW(windir, _countof(windir));
    if (!len || len >= _countof(windir) || windir[1] != L':' ||
        !((windir[0] >= L'A' && windir[0] <= L'Z') || (windir[0] >= L'a' && windir[0] <= L'z')))
        return (struct mount_points_scan_status){ .started = false, .complete = false, .eviction_safe = false };

    static const wchar_t suffix[] = L":\\ClusterStorage\\*";
    wchar_t pattern[_countof(suffix) + 1];
    pattern[0] = windir[0];
    memcpy(&pattern[1], suffix, sizeof(suffix));

    WIN32_FIND_DATAW fd;
    HANDLE h = FindFirstFileW(pattern, &fd);
    if (h == INVALID_HANDLE_VALUE) {
        DWORD err = GetLastError();
        if (err == ERROR_FILE_NOT_FOUND || err == ERROR_PATH_NOT_FOUND)
            return (struct mount_points_scan_status){ .started = true, .complete = true, .eviction_safe = true };

        nd_log(
            NDLS_COLLECTORS,
            NDLP_DEBUG,
            "Cannot enumerate ClusterStorage (error: %lu); keeping the previous mount point registry",
            err);
        return (struct mount_points_scan_status){ .started = false, .complete = false, .eviction_safe = false };
    }

    bool complete = true;
    bool eviction_safe = true;
    do {
        if (!(fd.dwFileAttributes & FILE_ATTRIBUTE_DIRECTORY) ||
            !(fd.dwFileAttributes & FILE_ATTRIBUTE_REPARSE_POINT))
            continue;

        if (fd.dwReserved0 != IO_REPARSE_TAG_MOUNT_POINT && fd.dwReserved0 != IO_REPARSE_TAG_CSV)
            continue;

        if (fd.cFileName[0] == L'.' &&
            (fd.cFileName[1] == L'\0' || (fd.cFileName[1] == L'.' && fd.cFileName[2] == L'\0')))
            continue;

        char name[ND_MOUNT_PATH_MAX];
        bool truncated = false;
        if (!utf16_to_utf8(name, sizeof(name), fd.cFileName, -1, &truncated) || truncated || !*name)
            continue;

        char path[ND_MOUNT_PATH_MAX];
        static const char prefix[] = ":\\ClusterStorage\\";
        if (strlen(name) + sizeof(prefix) + 1 > sizeof(path))
            continue;
        snprintfz(path, sizeof(path), "%c:\\ClusterStorage\\%s", (char)windir[0], name);

        wchar_t mount_path[ND_MOUNT_PATH_MAX];
        int mount_path_len = swprintf(
            mount_path, _countof(mount_path), L"%c:\\ClusterStorage\\%ls\\", windir[0], fd.cFileName);
        char volume_id[MAX_PATH + 1] = "";
        bool volume_id_found = mount_path_len >= 0 && (size_t)mount_path_len < _countof(mount_path) &&
                               volume_id_for_mount_path(mount_path, volume_id, sizeof(volume_id));
        if (fd.dwReserved0 == IO_REPARSE_TAG_MOUNT_POINT && !volume_id_found) {
            // Without the volume identity this path cannot be deduplicated safely. Keep it
            // uncertain for this refresh, but do not freeze eviction for unrelated volumes.
            complete = false;
            uncertain_mount_point_add(uncertain_paths, path, now_monotonic_usec());
            continue;
        }

        if (volume_id_found && mount_points_has_volume_id(paths, volume_ids, volume_id))
            continue;

        if (!logical_disk_is_excluded_from(path, excluded_devices)) {
            dictionary_set(paths, path, NULL, 0);
            if (volume_id_found && volume_ids)
                dictionary_set(volume_ids, path, volume_id, strlen(volume_id) + 1);
        }

    } while (FindNextFileW(h, &fd));

    // capture before FindClose(), which overwrites the thread's last error
    DWORD err = GetLastError();
    FindClose(h);

    if (err != ERROR_NO_MORE_FILES) {
        nd_log(
            NDLS_COLLECTORS,
            NDLP_DEBUG,
            "Cannot finish enumerating ClusterStorage (error: %lu); keeping the previous mount point registry",
            err);
        return (struct mount_points_scan_status){ .started = true, .complete = false, .eviction_safe = false };
    }

    return (struct mount_points_scan_status){ .started = true, .complete = complete, .eviction_safe = eviction_safe };
}

struct mount_points_scan_ops {
    struct mount_points_scan_status (*scan_volumes)(
        DICTIONARY *paths,
        DICTIONARY *devices,
        DICTIONARY *excluded_devices,
        DICTIONARY *failed_volume_ids,
        DICTIONARY *volume_ids,
        DICTIONARY *uncertain_paths,
        bool *device_mapping_complete);
    struct mount_points_scan_status (*scan_cluster_storage)(
        DICTIONARY *paths,
        DICTIONARY *excluded_devices,
        DICTIONARY *volume_ids,
        DICTIONARY *uncertain_paths,
        bool *device_mapping_complete);
};

static const struct mount_points_scan_ops mount_points_production_scan_ops = {
    .scan_volumes = mount_points_scan_volumes,
    .scan_cluster_storage = mount_points_scan_cluster_storage,
};

struct mount_points_snapshot {
    DICTIONARY *paths;
    DICTIONARY *devices;
    DICTIONARY *excluded_devices;
    DICTIONARY *volume_ids;
    DICTIONARY *failed_volume_ids;
    DICTIONARY *uncertain_paths;
    bool device_mapping_complete;
    struct mount_points_scan_status volumes;
    struct mount_points_scan_status cluster;
};

static void mount_points_snapshot_destroy(struct mount_points_snapshot *snapshot)
{
    if (!snapshot)
        return;

    dictionary_destroy(snapshot->paths);
    dictionary_destroy(snapshot->devices);
    dictionary_destroy(snapshot->excluded_devices);
    dictionary_destroy(snapshot->volume_ids);
    dictionary_destroy(snapshot->failed_volume_ids);
    dictionary_destroy(snapshot->uncertain_paths);
    freez(snapshot);
}

static struct mount_points_snapshot *mount_points_scan_with_ops(const struct mount_points_scan_ops *ops)
{
    struct mount_points_snapshot *snapshot = mallocz(sizeof(*snapshot));
    snapshot->paths = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->devices = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->excluded_devices = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->volume_ids = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->failed_volume_ids = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->uncertain_paths = dictionary_create_advanced(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_FIXED_SIZE, NULL, sizeof(usec_t));
    snapshot->device_mapping_complete = true;
    snapshot->volumes = ops->scan_volumes(
        snapshot->paths,
        snapshot->devices,
        snapshot->excluded_devices,
        snapshot->failed_volume_ids,
        snapshot->volume_ids,
        snapshot->uncertain_paths,
        &snapshot->device_mapping_complete);
    snapshot->cluster = ops->scan_cluster_storage(
        snapshot->paths,
        snapshot->excluded_devices,
        snapshot->volume_ids,
        snapshot->uncertain_paths,
        &snapshot->device_mapping_complete);
    return snapshot;
}

static void mount_points_worker(void *ptr __maybe_unused)
{
    size_t worker_id = (size_t)(uintptr_t)ptr;
    struct storage_worker_slot *slot = &mount_points_pool.slots[worker_id];
    DWORD previous_error_mode = storage_worker_enter(&mount_points_pool, worker_id);

    while (true) {
        netdata_mutex_lock(&volume_space_mutex);
        while (!mount_points_worker_stop && !slot->retired &&
               (!mount_points_pending_requests || mount_points_worker_results[worker_id]))
            netdata_cond_wait(&volume_space_cond, &volume_space_mutex);

        if (mount_points_worker_stop || slot->retired) {
            netdata_mutex_unlock(&volume_space_mutex);
            break;
        }

        mount_points_pending_requests--;
        storage_worker_begin_locked(&mount_points_pool, worker_id);
        uint64_t generation = ++mount_points_next_generation;
        netdata_mutex_unlock(&volume_space_mutex);

        struct mount_points_snapshot *snapshot = mount_points_scan_with_ops(&mount_points_production_scan_ops);

        netdata_mutex_lock(&volume_space_mutex);
        bool cancelled = slot->cancel_requested;
        bool stopping = mount_points_worker_stop;
        storage_worker_end_locked(&mount_points_pool, worker_id);
        struct mount_points_snapshot *discard = NULL;
        if (stopping || mount_points_worker_results[worker_id])
            discard = snapshot;
        else {
            if (cancelled || slot->retired) {
                // A timed-out scan is incomplete, not worthless. Publishing it through the partial
                // branch refreshes what was discovered while keeping eviction disabled. Discarding
                // it means a host whose enumeration always exceeds the deadline never publishes
                // anything: the registry stays empty and stale charts are never retired.
                snapshot->volumes.complete = false;
                snapshot->cluster.complete = false;
                snapshot->volumes.eviction_safe = false;
                snapshot->cluster.eviction_safe = false;
            }
            mount_points_worker_results[worker_id] = snapshot;
            mount_points_worker_result_generation[worker_id] = generation;
        }
        netdata_cond_broadcast(&volume_space_cond);
        netdata_mutex_unlock(&volume_space_mutex);

        // several dictionary_destroy() calls: never hold the shared mutex across them
        mount_points_snapshot_destroy(discard);
    }

    storage_worker_exit(&mount_points_pool, worker_id, previous_error_mode);
}

static void volume_space_discard_path_work(const char *name)
{
    if (!name || !*name)
        return;

    if (volume_space_cycle_results)
        dictionary_del(volume_space_cycle_results, name);

    if (volume_space_mutex_initialized) {
        netdata_mutex_lock(&volume_space_mutex);
        if (volume_space_results)
            dictionary_del(volume_space_results, name);
        if (volume_space_request)
            dictionary_del(volume_space_request, name);
        if (volume_space_latest_generation)
            dictionary_del(volume_space_latest_generation, name);
        netdata_mutex_unlock(&volume_space_mutex);
    } else {
        if (volume_space_results)
            dictionary_del(volume_space_results, name);
        if (volume_space_request)
            dictionary_del(volume_space_request, name);
        if (volume_space_latest_generation)
            dictionary_del(volume_space_latest_generation, name);
    }
}

static void logical_disks_invalidate_changed_volumes(
    DICTIONARY *previous_volume_ids, DICTIONARY *new_volume_ids)
{
    if (!logicalDisks || !previous_volume_ids || !new_volume_ids)
        return;

    void *old_id;
    dfe_start_read(previous_volume_ids, old_id)
    {
        const char *path = old_id_dfe.name;
        const char *new_id = dictionary_get(new_volume_ids, path);
        if (old_id && new_id && strcmp((const char *)old_id, new_id) != 0) {
            struct logical_disk *d = dictionary_get(logicalDisks, path);
            if (d)
                logical_disk_cleanup(d);
            volume_space_discard_path_work(path);
        }
    }
    dfe_done(old_id);
}

// The registry is a snapshot - volumes and CSVs are added and removed while we run - but it is
// rebuilt into fresh dictionaries and swapped in only once the scan actually produced one.
// Discarding the old snapshot first would make a transient enumeration failure indistinguishable
// from "every volume disappeared": mount-point-only instances (CSVs above all) would be evicted by
// logical_disk_evict_stale() and their charts obsoleted, and perflib instances that resolve through
// the device map would flip to their bare HarddiskVolumeN name and back a minute later.
static void mount_points_publish_snapshot(struct mount_points_snapshot *snapshot)
{
    usec_t now_ut = now_monotonic_usec();
    DICTIONARY *paths = snapshot->paths;
    DICTIONARY *discovered_paths = paths;
    DICTIONARY *devices = snapshot->devices;
    DICTIONARY *excluded_devices = snapshot->excluded_devices;
    DICTIONARY *volume_ids = snapshot->volume_ids;
    DICTIONARY *failed_volume_ids = snapshot->failed_volume_ids;
    DICTIONARY *scan_uncertain_paths = snapshot->uncertain_paths;
    struct mount_points_scan_status volumes = snapshot->volumes;
    struct mount_points_scan_status cluster = snapshot->cluster;
    bool discovery_ok = volumes.eviction_safe && cluster.eviction_safe;
    deviceMappingIncomplete = !snapshot->device_mapping_complete;
    DICTIONARY *previous_volume_ids = mountPointVolumeIds;
    DICTIONARY *uncertain_paths = dictionary_create_advanced(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_FIXED_SIZE, NULL, sizeof(usec_t));

    if (!discovery_ok || dictionary_entries(failed_volume_ids) || dictionary_entries(scan_uncertain_paths)) {
        if (!mountPointsDiscoveryWarningActive) {
            nd_log(
                NDLS_COLLECTORS,
                NDLP_WARNING,
                "PerflibStorage mount-point discovery is incomplete (volumes: %s, ClusterStorage: %s); retaining uncertain entries",
                volumes.complete ? "complete" : (volumes.started ? "partial" : "not started"),
                cluster.complete ? "complete" : (cluster.started ? "partial" : "not started"));
            mountPointsDiscoveryWarningActive = true;
        }

        // Uncertainty is decided against THIS scan's result, so it must be computed before the
        // previous registry is merged into `paths` below. Merging first would make every retained
        // path look rediscovered, leaving the uncertain set permanently empty.
        void *value;
        if (dictionary_entries(failed_volume_ids) && previous_volume_ids) {
            void *old_volume_id;
            dfe_start_read(previous_volume_ids, old_volume_id)
            {
                if (old_volume_id && dictionary_get(failed_volume_ids, old_volume_id))
                    if (!mount_points_contains(discovered_paths, old_volume_id_dfe.name))
                        uncertain_mount_point_add(uncertain_paths, old_volume_id_dfe.name, now_ut);
            }
            dfe_done(old_volume_id);
        }

        if (uncertainMountPoints) {
            dfe_start_read(uncertainMountPoints, value)
            {
                if (!mount_points_contains(discovered_paths, value_dfe.name))
                    if (value && *(usec_t *)value && now_ut - *(usec_t *)value < UNCERTAIN_MOUNT_POINT_GRACE_UT)
                        uncertain_mount_point_add(uncertain_paths, value_dfe.name, *(usec_t *)value);
            }
            dfe_done(value);
        }

        if (scan_uncertain_paths) {
            dfe_start_read(scan_uncertain_paths, value)
            {
                if (!mount_points_contains(discovered_paths, value_dfe.name))
                    uncertain_mount_point_add(
                        uncertain_paths,
                        value_dfe.name,
                        value && *(usec_t *)value ? *(usec_t *)value : now_ut);
            }
            dfe_done(value);
        }

        // Keep old entries only when the scan cannot establish an enumeration boundary, or when the
        // individual path/volume is known to be uncertain. Fresh scans must otherwise be allowed to
        // age out entries that are no longer present.
        if (mountPoints) {
            dfe_start_read(mountPoints, value)
            {
                bool retain = !discovery_ok;
                bool old_uncertain = uncertainMountPoints && dictionary_get(uncertainMountPoints, value_dfe.name);
                if (retain && old_uncertain && !uncertain_mount_point_active(value_dfe.name, now_ut))
                    retain = false;
                const char *old_volume_id = previous_volume_ids
                                                ? dictionary_get(previous_volume_ids, value_dfe.name)
                                                : NULL;
                if (!retain && old_volume_id && dictionary_get(failed_volume_ids, old_volume_id))
                    retain = true;
                if (!retain && scan_uncertain_paths && dictionary_get(scan_uncertain_paths, value_dfe.name))
                    retain = true;
                if (!retain && uncertain_mount_point_active(value_dfe.name, now_ut))
                    retain = true;
                if (retain)
                    dictionary_set(paths, value_dfe.name, NULL, 0);
            }
            dfe_done(value);
        }
        // Carry a previous identity forward only for a path that survived into this registry,
        // otherwise every path ever seen keeps a row for as long as the scans stay incomplete.
        void *volume_id;
        if (previous_volume_ids) {
            dfe_start_read(previous_volume_ids, volume_id)
            {
                if (volume_id && mount_points_contains(paths, volume_id_dfe.name))
                    if (!dictionary_get(volume_ids, volume_id_dfe.name))
                        dictionary_set(volume_ids, volume_id_dfe.name, volume_id, strlen(volume_id) + 1);
            }
            dfe_done(volume_id);
        }

        // A device number can be reused after a volume is removed. Carry a previous mapping only
        // when its path is still present and has a known volume identity in this snapshot.
        if (deviceMountPaths && snapshot->device_mapping_complete) {
            dfe_start_read(deviceMountPaths, value)
            {
                if (value && mount_points_contains(paths, value) && dictionary_get(volume_ids, value) &&
                    !dictionary_get(devices, value_dfe.name))
                    dictionary_set(devices, value_dfe.name, value, strlen(value) + 1);
            }
            dfe_done(value);
        }
        // A device the scan mapped to a path is no longer excluded by its bare name, e.g. after Windows
        // reused the device number for another volume.
        if (excludedDeviceNames && snapshot->device_mapping_complete) {
            dfe_start_read(excludedDeviceNames, value)
            {
                if (value && !dictionary_get(excluded_devices, value_dfe.name) &&
                    !dictionary_get(devices, value_dfe.name))
                    dictionary_set(excluded_devices, value_dfe.name, value, strlen(value) + 1);
            }
            dfe_done(value);
        }

        dictionary_destroy(mountPoints);
        dictionary_destroy(deviceMountPaths);
        dictionary_destroy(excludedDeviceNames);
        logical_disks_invalidate_changed_volumes(previous_volume_ids, volume_ids);
        dictionary_destroy(previous_volume_ids);
        dictionary_destroy(uncertainMountPoints);
        dictionary_destroy(failed_volume_ids);
        dictionary_destroy(scan_uncertain_paths);
        mountPoints = paths;
        deviceMountPaths = devices;
        excludedDeviceNames = excluded_devices;
        mountPointVolumeIds = volume_ids;
        uncertainMountPoints = uncertain_paths;
        mountPointsEvictionSafe = discovery_ok;
        mountPointsPrimed = true;
        snapshot->paths = NULL;
        snapshot->devices = NULL;
        snapshot->excluded_devices = NULL;
        snapshot->volume_ids = NULL;
        snapshot->failed_volume_ids = NULL;
        snapshot->uncertain_paths = NULL;
        mount_points_snapshot_destroy(snapshot);
        return;
    }

    if (mountPointsDiscoveryWarningActive) {
        nd_log(NDLS_COLLECTORS, NDLP_WARNING, "PerflibStorage mount-point discovery recovered");
        mountPointsDiscoveryWarningActive = false;
    }

    dictionary_destroy(mountPoints);
    dictionary_destroy(deviceMountPaths);
    dictionary_destroy(excludedDeviceNames);
    logical_disks_invalidate_changed_volumes(previous_volume_ids, volume_ids);
    dictionary_destroy(previous_volume_ids);
    dictionary_destroy(uncertainMountPoints);
    dictionary_destroy(failed_volume_ids);
    dictionary_destroy(scan_uncertain_paths);
    mountPoints = paths;
    deviceMountPaths = devices;
    excludedDeviceNames = excluded_devices;
    mountPointVolumeIds = volume_ids;
    uncertainMountPoints = uncertain_paths;
    mountPointsEvictionSafe = true;
    mountPointsPrimed = true;
    snapshot->paths = NULL;
    snapshot->devices = NULL;
    snapshot->excluded_devices = NULL;
    snapshot->volume_ids = NULL;
    snapshot->failed_volume_ids = NULL;
    snapshot->uncertain_paths = NULL;
    mount_points_snapshot_destroy(snapshot);
}

static void mount_points_refresh_with_ops(usec_t now_ut, const struct mount_points_scan_ops *ops)
{
    if (mountPointsRefreshedUT && now_ut - mountPointsRefreshedUT < MOUNT_POINTS_REFRESH_EVERY_UT)
        return;

    // Back off on failure too: retrying a failing enumeration every second would cost more than the
    // stale snapshot it is trying to replace.
    mountPointsRefreshedUT = now_ut;
    mount_points_publish_snapshot(mount_points_scan_with_ops(ops));
}

static void mount_points_cancel_expired(void)
{
    storage_worker_pool_cancel_expired(&mount_points_pool);
}

static void mount_points_collect_results(void)
{
    struct mount_points_snapshot *snapshots[MOUNT_POINTS_WORKER_SLOT_COUNT] = {0};
    uint64_t generations[MOUNT_POINTS_WORKER_SLOT_COUNT] = {0};

    netdata_mutex_lock(&volume_space_mutex);
    for (size_t i = 0; i < MOUNT_POINTS_WORKER_SLOT_COUNT; i++) {
        snapshots[i] = mount_points_worker_results[i];
        generations[i] = mount_points_worker_result_generation[i];
        mount_points_worker_results[i] = NULL;
        mount_points_worker_result_generation[i] = 0;
    }
    netdata_cond_broadcast(&volume_space_cond);
    netdata_mutex_unlock(&volume_space_mutex);

    size_t selected = MOUNT_POINTS_WORKER_SLOT_COUNT;
    for (size_t i = 0; i < MOUNT_POINTS_WORKER_SLOT_COUNT; i++) {
        if (!snapshots[i])
            continue;
        if (selected == MOUNT_POINTS_WORKER_SLOT_COUNT || generations[i] > generations[selected])
            selected = i;
    }

    for (size_t i = 0; i < MOUNT_POINTS_WORKER_SLOT_COUNT; i++) {
        if (i == selected || !snapshots[i])
            continue;
        mount_points_snapshot_destroy(snapshots[i]);
    }

    if (selected != MOUNT_POINTS_WORKER_SLOT_COUNT) {
        if (generations[selected] > mount_points_published_generation) {
            mount_points_publish_snapshot(snapshots[selected]);
            mount_points_published_generation = generations[selected];
        }
        else
            mount_points_snapshot_destroy(snapshots[selected]);
    }
}

static void mount_points_refresh(usec_t now_ut)
{
    mount_points_cancel_expired();
    mount_points_collect_results();

    netdata_mutex_lock(&volume_space_mutex);
    size_t active = mount_points_pending_requests;
    for (size_t i = 0; i < MOUNT_POINTS_WORKER_SLOT_COUNT; i++) {
        // a quarantined worker is not capacity: its busy flag never clears while its call is wedged,
        // and counting it would block every future refresh even with idle replacements available
        struct storage_worker_slot *slot = &mount_points_pool.slots[i];
        if ((slot->busy && !slot->retired) || mount_points_worker_results[i])
            active++;
    }

    bool refresh_due =
        !mountPointsRefreshedUT || now_ut - mountPointsRefreshedUT >= MOUNT_POINTS_REFRESH_EVERY_UT;
    if (refresh_due)
        mountPointsEvictionSafe = false;

    if (!mount_points_worker_stop && active < MOUNT_POINTS_WORKER_COUNT && refresh_due) {
        mount_points_pending_requests++;
        mountPointsRefreshedUT = now_ut;
        netdata_cond_broadcast(&volume_space_cond);
    }
    netdata_mutex_unlock(&volume_space_mutex);
}

// Perflib names a letterless volume after its device (HarddiskVolumeN). Publish it under a mount
// path when it has one, so the instance is recognizable and its metadata can be queried.
static void logical_disk_resolve_name(const char *instance, char *dst, size_t dst_size)
{
    if (!strpbrk(instance, ":\\")) {
        const char *mount_path = dictionary_get(deviceMountPaths, instance);
        if (mount_path && *mount_path) {
            snprintfz(dst, dst_size, "%s", mount_path);
            return;
        }
    }

    snprintfz(dst, dst_size, "%s", instance);
    canonicalize_mount_path(dst, dst_size);
}

// Volume metadata: filesystem, serial number and read-only state. The perflib instance name is
// UTF-8, so the wide APIs are the only correct way to pass it back to Windows.
static STRING *getFileSystemType(struct logical_disk *d, const char *diskName)
{
    wchar_t rootPath[ND_MOUNT_PATH_MAX];
    if (!volume_root_path_w(diskName, rootPath, _countof(rootPath)))
        return NULL;

    d->DriveType = GetDriveTypeW(rootPath);

    wchar_t volumeName[MAX_PATH + 1] = {0};
    wchar_t fileSystemName[64] = {0};
    DWORD serialNumber = 0;
    DWORD maxComponentLength = 0;
    DWORD fileSystemFlags = 0;

    if (!GetVolumeInformationW(
            rootPath,
            volumeName,
            _countof(volumeName),
            &serialNumber,
            &maxComponentLength,
            &fileSystemFlags,
            fileSystemName,
            _countof(fileSystemName)))
        return NULL;

    d->readonly = fileSystemFlags & FILE_READ_ONLY_VOLUME;
    d->readonly_known = true;
    d->SerialNumber = serialNumber;

    char fileSystem[128];
    bool truncated = false;
    if (!utf16_to_utf8(fileSystem, sizeof(fileSystem), fileSystemName, -1, &truncated) || truncated || !*fileSystem)
        return NULL;

    for (char *c = fileSystem; *c; c++)
        *c = (char)tolower((uint8_t)*c);

    return string_strdupz(fileSystem);
}

static bool logical_disk_metadata_due(const struct logical_disk *d, usec_t now_ut)
{
    return d && !d->collected_metadata &&
           (!d->metadata_retry_after || now_ut >= d->metadata_retry_after);
}

static void logical_disk_apply_metadata(
    struct logical_disk *d, const struct volume_space_result *result, usec_t now_ut)
{
    if (!result || !result->metadata_attempted)
        return;

    if (result->drive_type)
        d->DriveType = result->drive_type;

    if (result->metadata_success) {
        if (d->collected_metadata && d->SerialNumber && result->serial_number &&
            d->SerialNumber != result->serial_number) {
            d->readonly = false;
            d->readonly_known = false;
        }
        d->SerialNumber = result->serial_number;
        d->readonly = result->readonly;
        d->readonly_known = true;
        string_freez(d->filesystem);
        d->filesystem = string_strdupz(result->filesystem);
        d->collected_metadata = true;
        d->metadata_retry_after = 0;
    } else {
        if (result->readonly_known) {
            d->readonly = result->readonly;
            d->readonly_known = true;
        }
        d->metadata_retry_after = now_ut + METADATA_RETRY_EVERY_UT;
    }
}

static const char *drive_type_to_str(UINT type)
{
    switch (type) {
        default:
        case 0:
            return "unknown";
        case 1:
            return "norootdir";
        case 2:
            return "removable";
        case 3:
            return "fixed";
        case 4:
            return "remote";
        case 5:
            return "cdrom";
        case 6:
            return "ramdisk";
    }
}

// Space for a perflib instance. The Win32 APIs are authoritative and report bytes; the perflib
// "% Free Space" counter (free/total in MiB) is only the fallback for volumes they cannot open.
typedef bool (*volume_space_fn)(const char *name, uint64_t *total_bytes, uint64_t *free_bytes);

static bool logical_disk_set_space(
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    PERF_INSTANCE_DEFINITION *pi,
    struct logical_disk *d,
    const char *name,
    volume_space_fn space)
{
    if (space) {
        uint64_t total_bytes, free_bytes;
        if (space(name, &total_bytes, &free_bytes)) {
            d->divisor = GIGA_FACTOR;
            d->percentDiskFree.current.Data = (ULONGLONG)free_bytes;
            d->percentDiskFree.current.Time = (LONGLONG)total_bytes;
            return true;
        }
    }

    const struct volume_space_result *result =
        volume_space_cycle_results ? dictionary_get(volume_space_cycle_results, name) : NULL;
    if (result && result->success) {
        d->divisor = GIGA_FACTOR;
        d->percentDiskFree.current.Data = (ULONGLONG)result->free_bytes;
        d->percentDiskFree.current.Time = (LONGLONG)result->total_bytes;
        return true;
    }

    if (!perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->percentDiskFree))
        return false;

    if (d->percentDiskFree.current.Data > UINT64_MAX / MEGA_FACTOR ||
        d->percentDiskFree.current.Time > UINT64_MAX / MEGA_FACTOR)
        return false;

    d->percentDiskFree.current.Data *= MEGA_FACTOR;
    d->percentDiskFree.current.Time *= MEGA_FACTOR;
    d->divisor = GIGA_FACTOR;
    return true;
}

static void logical_disk_path_chart_id(const char *name, char *buffer, size_t buffer_size)
{
    snprintfz(buffer, buffer_size, "%s", name);
    netdata_fix_chart_id(buffer);
    size_t len = strnlen(buffer, buffer_size);
    XXH64_hash_t hash = XXH3_64bits(name, strnlen(name, ND_MOUNT_PATH_MAX));
    snprintfz(buffer + len, buffer_size - len, "_%016llx", (unsigned long long)hash);
}

static const char *logical_disk_chart_id(
    const struct logical_disk *d, const char *name, char *buffer, size_t buffer_size)
{
    // Preserve legacy identities; new path IDs include a raw-name hash because sanitization is not injective.
    if (d->st_disk_space || !strchr(name, '\\') ||
        rrdset_find_bytype(localhost, "disk_space", name, true))
        return name;

    logical_disk_path_chart_id(name, buffer, buffer_size);
    return buffer;
}

static void logical_disk_labels(struct logical_disk *d, const char *name)
{
    rrdlabels_add(d->st_disk_space->rrdlabels, "mount_point", name, RRDLABEL_SRC_AUTO);
    rrdlabels_add(d->st_disk_space->rrdlabels, "drive_type", drive_type_to_str(d->DriveType), RRDLABEL_SRC_AUTO);
    rrdlabels_add(
        d->st_disk_space->rrdlabels,
        "filesystem",
        d->filesystem ? string2str(d->filesystem) : "unknown",
        RRDLABEL_SRC_AUTO);
    rrdlabels_add(d->st_disk_space->rrdlabels, "rw_mode", d->readonly ? "ro" : "rw", RRDLABEL_SRC_AUTO);

    char buf[UINT64_HEX_MAX_LENGTH];
    print_uint64_hex(buf, d->SerialNumber);
    rrdlabels_add(d->st_disk_space->rrdlabels, "serial_number", buf, RRDLABEL_SRC_AUTO);
}

// Predicate to decide if disk.space chart creation/update should be skipped (#24150)
static inline bool logical_disk_space_chart_skipped(const struct logical_disk *d)
{
    return d && (d->DriveType == 5 /* DRIVE_CDROM */ || (d->readonly_known && d->readonly));
}

// Handles volume recovery from a transient space query failure.
// Invalidates cached metadata to trigger collection while preserving readonly_known.
static inline void logical_disk_handle_space_recovery(struct logical_disk *d)
{
    if (d && d->space_failed_since) {
        d->collected_metadata = false;
        d->metadata_retry_after = 0;
        d->space_failed_since = 0;
    }
}

// percentDiskFree carries the free space in Data and the size of the volume in Time, both scaled by
// divisor. Shared by the perflib pass and the mount point pass so every volume looks the same.
static void logical_disk_chart(struct logical_disk *d, const char *name, int update_every)
{
    // Skip optical drives (CD-ROM/DVD) and read-only volumes to prevent permanent critical alerts (#24150).
    if (logical_disk_space_chart_skipped(d)) {
        if (d->st_disk_space) {
            rrdset_is_obsolete___safe_from_collector_thread(d->st_disk_space);
            d->st_disk_space = NULL;
        }
        return;
    }

    if (!d->st_disk_space) {
        char chart_id[RRD_ID_LENGTH_MAX + 1];
        const char *id = logical_disk_chart_id(d, name, chart_id, sizeof(chart_id));
        d->st_disk_space = rrdset_create_localhost(
            "disk_space",
            id,
            NULL,
            name,
            "disk.space",
            "Disk Space Usage",
            "GiB",
            PLUGIN_WINDOWS_NAME,
            "PerflibStorage",
            NETDATA_CHART_PRIO_DISKSPACE_SPACE,
            update_every,
            RRDSET_TYPE_STACKED);

        d->rd_disk_space_free = rrddim_add(d->st_disk_space, "avail", NULL, 1, d->divisor, RRD_ALGORITHM_ABSOLUTE);
        d->rd_disk_space_used = rrddim_add(d->st_disk_space, "used", NULL, 1, d->divisor, RRD_ALGORITHM_ABSOLUTE);
        d->chart_divisor = d->divisor;
    }
    else if (d->chart_divisor != d->divisor) {
        // the source switched between the Win32 APIs (bytes) and the perflib counter (MiB)
        rrddim_set_divisor(d->st_disk_space, d->rd_disk_space_free, (int32_t)d->divisor);
        rrddim_set_divisor(d->st_disk_space, d->rd_disk_space_used, (int32_t)d->divisor);
        d->chart_divisor = d->divisor;
    }

    logical_disk_labels(d, name);

    // the perflib counter reports free space that can exceed the reported size on some volumes
    ULONGLONG free_space = d->percentDiskFree.current.Data;
    ULONGLONG total_space = (ULONGLONG)d->percentDiskFree.current.Time;
    ULONGLONG used_space = (total_space > free_space) ? total_space - free_space : 0;

    rrddim_set_by_pointer(d->st_disk_space, d->rd_disk_space_free, (collected_number)free_space);
    rrddim_set_by_pointer(d->st_disk_space, d->rd_disk_space_used, (collected_number)used_space);
    rrdset_done(d->st_disk_space);
}

struct logical_disk_collection_ops {
    PERF_OBJECT_TYPE *(*find_object)(PERF_DATA_BLOCK *pDataBlock, const char *name);
    PERF_INSTANCE_DEFINITION *(*next_instance)(
        PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType, PERF_INSTANCE_DEFINITION *lastInstance);
    BOOL (*get_instance_name)(
        PERF_DATA_BLOCK *pDataBlock,
        PERF_OBJECT_TYPE *pObjectType,
        PERF_INSTANCE_DEFINITION *pInstance,
        char *buffer,
        size_t bufferLen);
    void (*collect_instance)(
        PERF_DATA_BLOCK *pDataBlock,
        PERF_OBJECT_TYPE *pObjectType,
        PERF_INSTANCE_DEFINITION *pInstance,
        const char *name,
        int update_every,
        usec_t now_ut);
};

// A Perflib sample proves the volume is alive, so an older Win32 failure must not keep ageing: the
// grace period only counts while no producer has data, otherwise a volume Perflib omits for a single
// cycle long after a timeout would be evicted immediately.
static void logical_disk_mark_perflib_collected(struct logical_disk *d, usec_t now_ut)
{
    d->last_collected = now_ut;
    d->space_failed_since = 0;
}

static void logical_disk_collect_instance(
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    PERF_INSTANCE_DEFINITION *pi,
    const char *name,
    int update_every,
    usec_t now_ut)
{
    DICTIONARY *dict = logicalDisks;

    // A bare device name duplicates the volume's own mount-path chart whenever the alias is known,
    // and cannot be attributed at all before the registry is first published. Suppress it only while
    // unprimed, or when this specific device is one the scan could not map.
    if (!strpbrk(name, ":\\") &&
        (!mountPointsPrimed || (deviceMappingIncomplete && !dictionary_get(deviceMountPaths, name))))
        return;

    char resolved_name[ND_MOUNT_PATH_MAX];
    logical_disk_resolve_name(name, resolved_name, sizeof(resolved_name));
    if (logical_disk_is_excluded(resolved_name))
        return;

    struct logical_disk *d = dictionary_set(dict, resolved_name, NULL, sizeof(*d));
    const struct volume_space_result *result =
        volume_space_cycle_results ? dictionary_get(volume_space_cycle_results, resolved_name) : NULL;
    if (result && result->success)
        logical_disk_handle_space_recovery(d);
    logical_disk_apply_metadata(d, result, now_ut);
    if (volume_space_extra_targets)
        dictionary_set(volume_space_extra_targets, resolved_name, NULL, 0);

    if (!logical_disk_set_space(pDataBlock, pObjectType, pi, d, resolved_name, NULL))
        return;

    logical_disk_mark_perflib_collected(d, now_ut);

    // chart creation belongs to logical_disk_chart(), so both producers emit the same chart
    logical_disk_chart(d, resolved_name, update_every);
}

static bool do_logical_disk_with_ops(
    PERF_DATA_BLOCK *pDataBlock,
    int update_every,
    usec_t now_ut,
    const struct logical_disk_collection_ops *ops,
    char *instance_name,
    size_t instance_name_size)
{
    PERF_OBJECT_TYPE *pObjectType = ops->find_object(pDataBlock, "LogicalDisk");
    if (!pObjectType)
        return false;

    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = ops->next_instance(pDataBlock, pObjectType, pi);
        if (!pi)
            break;

        if (!ops->get_instance_name(pDataBlock, pObjectType, pi, instance_name, instance_name_size))
            strncpyz(instance_name, "[unknown]", instance_name_size - 1);

        if (strcasecmp(instance_name, "_Total") == 0 || logical_disk_is_excluded(instance_name))
            continue;

        ops->collect_instance(pDataBlock, pObjectType, pi, instance_name, update_every, now_ut);
    }

    return true;
}

static bool mount_points_contains(DICTIONARY *paths, const char *name)
{
    const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(paths, name);
    if (!item)
        return false;

    dictionary_acquired_item_release(paths, item);
    return true;
}

static bool uncertain_mount_point_active(const char *name, usec_t now_ut)
{
    if (!uncertainMountPoints)
        return false;

    usec_t *since = dictionary_get(uncertainMountPoints, name);
    return since && *since && now_ut >= *since && now_ut - *since < UNCERTAIN_MOUNT_POINT_GRACE_UT;
}

static bool logical_disk_collected_this_cycle(const struct logical_disk *d, usec_t now_ut)
{
    return d && d->last_collected == now_ut;
}

static bool logical_disk_should_evict(
    const struct logical_disk *d, const char *name, usec_t now_ut, bool logical_collected)
{
    if (!d || d->last_collected >= now_ut)
        return false;

    // A Perflib-only chart has no trustworthy producer during a failed LogicalDisk pass. A
    // mount-point chart remains independently governed by discovery and its Win32 space query.
    if (!logical_collected && !d->mount_point_source)
        return false;

    if (uncertain_mount_point_active(name, now_ut))
        return false;

    if (mountPoints && mount_points_contains(mountPoints, name))
        return d->space_failed_since && now_ut >= d->space_failed_since &&
               now_ut - d->space_failed_since >= SPACE_FAILURE_GRACE_UT;

    return true;
}

// Volumes perflib does not list: Cluster Shared Volumes, and any volume mounted into a folder that
// perflib skipped. Runs after the perflib pass, so volumes already collected this cycle are left
// alone and never produce a second chart. Space queries are completed by the slow worker.
static bool do_mount_points(DICTIONARY *results, int update_every, usec_t now_ut)
{
    if (!results)
        return false;

    struct volume_space_result *result;
    dfe_start_read(results, result)
    {
        const char *name = result_dfe.name;

        if (!result->success) {
            struct logical_disk *failed = dictionary_get(logicalDisks, name);
            if (failed && !failed->space_failed_since)
                failed->space_failed_since = now_ut;
            continue;
        }

        if (logical_disk_is_excluded(name) || !mount_points_contains(mountPoints, name))
            continue;

        struct logical_disk *d = dictionary_get(logicalDisks, name);
        if (logical_disk_collected_this_cycle(d, now_ut)) {
            d->mount_point_source = true;
            continue;
        }

        d = dictionary_set(logicalDisks, name, NULL, sizeof(*d));
        d->mount_point_source = true;
        logical_disk_handle_space_recovery(d);

        logical_disk_apply_metadata(d, result, now_ut);

        d->divisor = GIGA_FACTOR;
        d->percentDiskFree.current.Data = (ULONGLONG)result->free_bytes;
        d->percentDiskFree.current.Time = (LONGLONG)result->total_bytes;
        d->last_collected = now_ut;

        logical_disk_chart(d, name, update_every);
    }
    dfe_done(result);
    return true;
}

// Evict entries absent from a reliable discovery boundary. Perflib-only entries also require a
// successful LogicalDisk pass; mount-point entries have an independent Win32 producer.
static void logical_disk_evict_stale(usec_t now_ut, bool logical_collected)
{
    struct logical_disk *d;
    dfe_start_write(logicalDisks, d)
    {
        if (logical_disk_should_evict(d, d_dfe.name, now_ut, logical_collected))
            dictionary_del(logicalDisks, d_dfe.name);
    }
    dfe_done(d);
    dictionary_garbage_collect(logicalDisks);
}

static const struct logical_disk_collection_ops logical_disk_production_ops = {
    .find_object = perflibFindObjectTypeByName,
    .next_instance = perflibForEachInstance,
    .get_instance_name = getInstanceName,
    .collect_instance = logical_disk_collect_instance,
};

static bool do_logical_disk(PERF_DATA_BLOCK *pDataBlock, int update_every, usec_t now_ut)
{
    bool collected = do_logical_disk_with_ops(
        pDataBlock,
        update_every,
        now_ut,
        &logical_disk_production_ops,
        windows_shared_buffer,
        sizeof(windows_shared_buffer));

    // eviction is deliberately not done here - see logical_disk_evict_stale()
    return collected;
}

struct logical_disk_unittest_fixture {
    PERF_OBJECT_TYPE object;
    PERF_INSTANCE_DEFINITION instances[3];
    const char *names[3];
    const char *requested_object;
    char collected[3][128];
    size_t collected_count;
};

static struct logical_disk_unittest_fixture *logical_disk_unittest_fixture = NULL;

static PERF_OBJECT_TYPE *logical_disk_unittest_find_object(PERF_DATA_BLOCK *pDataBlock __maybe_unused, const char *name)
{
    logical_disk_unittest_fixture->requested_object = name;
    return strcmp(name, "LogicalDisk") == 0 ? &logical_disk_unittest_fixture->object : NULL;
}

static PERF_INSTANCE_DEFINITION *logical_disk_unittest_next_instance(
    PERF_DATA_BLOCK *pDataBlock __maybe_unused,
    PERF_OBJECT_TYPE *pObjectType __maybe_unused,
    PERF_INSTANCE_DEFINITION *lastInstance)
{
    size_t index = lastInstance ? (size_t)(lastInstance - logical_disk_unittest_fixture->instances) + 1 : 0;
    return index < (size_t)logical_disk_unittest_fixture->object.NumInstances ?
               &logical_disk_unittest_fixture->instances[index] :
               NULL;
}

static BOOL logical_disk_unittest_get_instance_name(
    PERF_DATA_BLOCK *pDataBlock __maybe_unused,
    PERF_OBJECT_TYPE *pObjectType __maybe_unused,
    PERF_INSTANCE_DEFINITION *pInstance,
    char *buffer,
    size_t bufferLen)
{
    size_t index = (size_t)(pInstance - logical_disk_unittest_fixture->instances);
    strncpyz(buffer, logical_disk_unittest_fixture->names[index], bufferLen - 1);
    return TRUE;
}

static void logical_disk_unittest_collect_instance(
    PERF_DATA_BLOCK *pDataBlock __maybe_unused,
    PERF_OBJECT_TYPE *pObjectType __maybe_unused,
    PERF_INSTANCE_DEFINITION *pInstance __maybe_unused,
    const char *name,
    int update_every __maybe_unused,
    usec_t now_ut __maybe_unused)
{
    size_t index = logical_disk_unittest_fixture->collected_count++;
    strncpyz(
        logical_disk_unittest_fixture->collected[index],
        name,
        sizeof(logical_disk_unittest_fixture->collected[index]) - 1);
}

static const struct logical_disk_collection_ops logical_disk_unittest_ops = {
    .find_object = logical_disk_unittest_find_object,
    .next_instance = logical_disk_unittest_next_instance,
    .get_instance_name = logical_disk_unittest_get_instance_name,
    .collect_instance = logical_disk_unittest_collect_instance,
};

static int logical_disk_chart_id_unittest_run(void)
{
    char first[RRD_ID_LENGTH_MAX + 1];
    char second[RRD_ID_LENGTH_MAX + 1];
    logical_disk_path_chart_id("C:\\mount one", first, sizeof(first));
    logical_disk_path_chart_id("C:\\mount_one", second, sizeof(second));

    if (!strcmp(first, second)) {
        fprintf(stderr, "perflib storage unittest: normalized mount paths share a chart ID\n");
        return 1;
    }

    return 0;
}

static int logical_disk_unittest_run(
    const char *pattern,
    size_t expected_collected,
    const char *expected_first,
    const char *expected_second)
{
    struct logical_disk_unittest_fixture fixture = {
        .object = {.NumInstances = 3},
        .names = {"_Total", "C:", "Z:\\ASSUREDRECOVERYTEMP\\volume"},
    };
    char instance_name[128];
    SIMPLE_PATTERN *previous_pattern = excluded_logical_disk_paths;
    int errors = 0;

    excluded_logical_disk_paths = simple_pattern_create(pattern, NULL, SIMPLE_PATTERN_EXACT, false);
    logical_disk_unittest_fixture = &fixture;

    if (!do_logical_disk_with_ops(
            (PERF_DATA_BLOCK *)&fixture,
            1,
            1,
            &logical_disk_unittest_ops,
            instance_name,
            sizeof(instance_name))) {
        fprintf(stderr, "perflib storage unittest: failed to find LogicalDisk\n");
        errors++;
    }

    if (!fixture.requested_object || strcmp(fixture.requested_object, "LogicalDisk") != 0) {
        fprintf(stderr, "perflib storage unittest: queried the wrong Perflib object\n");
        errors++;
    }

    if (fixture.collected_count != expected_collected ||
        (expected_first && (!fixture.collected_count || strcmp(fixture.collected[0], expected_first) != 0)) ||
        (expected_second && (fixture.collected_count < 2 || strcmp(fixture.collected[1], expected_second) != 0))) {
        fprintf(stderr,
                "perflib storage unittest: expected %zu collected instances, got %zu\n",
                expected_collected,
                fixture.collected_count);
        errors++;
    }

    logical_disk_unittest_fixture = NULL;
    simple_pattern_free(excluded_logical_disk_paths);
    excluded_logical_disk_paths = previous_pattern;
    return errors;
}

// The scan stubs deliberately populate before failing: a real enumeration can add several volumes
// and then fail part way, so the partial snapshot is merged while protecting only failed volumes.
static unsigned mount_points_unittest_volume_scans;
static unsigned mount_points_unittest_csv_scans;

static struct mount_points_scan_status mount_points_unittest_status(bool complete)
{
    return (struct mount_points_scan_status){ .started = true, .complete = complete, .eviction_safe = complete };
}

static struct mount_points_scan_status mount_points_unittest_scan_volumes_ok(
    DICTIONARY *paths,
    DICTIONARY *devices,
    DICTIONARY *excluded_devices __maybe_unused,
    DICTIONARY *failed_volume_ids __maybe_unused,
    DICTIONARY *volume_ids,
    DICTIONARY *uncertain_paths __maybe_unused,
    bool *device_mapping_complete __maybe_unused)
{
    mount_points_unittest_volume_scans++;
    dictionary_set(paths, "C:", NULL, 0);
    dictionary_set(devices, "HarddiskVolume7", (void *)"C:", sizeof("C:"));
    dictionary_set(devices, "HarddiskVolume9", (void *)"D:", sizeof("D:"));
    if (volume_ids)
        dictionary_set(volume_ids, "C:", "Volume{failed}", sizeof("Volume{failed}"));
    return mount_points_unittest_status(true);
}

static struct mount_points_scan_status mount_points_unittest_scan_volumes_fail(
    DICTIONARY *paths,
    DICTIONARY *devices,
    DICTIONARY *excluded_devices __maybe_unused,
    DICTIONARY *failed_volume_ids,
    DICTIONARY *volume_ids __maybe_unused,
    DICTIONARY *uncertain_paths __maybe_unused,
    bool *device_mapping_complete __maybe_unused)
{
    mount_points_unittest_volume_scans++;
    // two paths, so a leaked partial snapshot also differs from the retained one by entry count
    dictionary_set(paths, "E:", NULL, 0);
    dictionary_set(paths, "F:", NULL, 0);
    dictionary_set(devices, "HarddiskVolume9", (void *)"E:", sizeof("E:"));
    dictionary_set(failed_volume_ids, "Volume{failed}", "Volume{failed}", sizeof("Volume{failed}"));
    return (struct mount_points_scan_status){ .started = true, .complete = false, .eviction_safe = true };
}

static struct mount_points_scan_status mount_points_unittest_scan_volumes_partial_resolved(
    DICTIONARY *paths,
    DICTIONARY *devices,
    DICTIONARY *excluded_devices __maybe_unused,
    DICTIONARY *failed_volume_ids,
    DICTIONARY *volume_ids,
    DICTIONARY *uncertain_paths __maybe_unused,
    bool *device_mapping_complete __maybe_unused)
{
    mount_points_unittest_volume_scans++;
    dictionary_set(paths, "C:", NULL, 0);
    dictionary_set(paths, "G:", NULL, 0);
    dictionary_set(devices, "HarddiskVolume7", (void *)"C:", sizeof("C:"));
    dictionary_set(failed_volume_ids, "Volume{failed}", "Volume{failed}", sizeof("Volume{failed}"));
    dictionary_set(volume_ids, "C:", "Volume{failed}", sizeof("Volume{failed}"));
    return (struct mount_points_scan_status){ .started = true, .complete = false, .eviction_safe = true };
}

static struct mount_points_scan_status mount_points_unittest_scan_csv_ok(
    DICTIONARY *paths,
    DICTIONARY *excluded_devices __maybe_unused,
    DICTIONARY *volume_ids __maybe_unused,
    DICTIONARY *uncertain_paths __maybe_unused,
    bool *device_mapping_complete __maybe_unused)
{
    mount_points_unittest_csv_scans++;
    dictionary_set(paths, "C:\\ClusterStorage\\Volume1", NULL, 0);
    return mount_points_unittest_status(true);
}

static struct mount_points_scan_status mount_points_unittest_scan_csv_fail(
    DICTIONARY *paths,
    DICTIONARY *excluded_devices __maybe_unused,
    DICTIONARY *volume_ids __maybe_unused,
    DICTIONARY *uncertain_paths __maybe_unused,
    bool *device_mapping_complete __maybe_unused)
{
    mount_points_unittest_csv_scans++;
    dictionary_set(paths, "C:\\ClusterStorage\\Volume2", NULL, 0);
    return (struct mount_points_scan_status){ .started = true, .complete = false, .eviction_safe = false };
}

static const struct mount_points_scan_ops mount_points_unittest_ops_ok = {
    .scan_volumes = mount_points_unittest_scan_volumes_ok,
    .scan_cluster_storage = mount_points_unittest_scan_csv_ok,
};

static const struct mount_points_scan_ops mount_points_unittest_ops_volumes_fail = {
    .scan_volumes = mount_points_unittest_scan_volumes_fail,
    .scan_cluster_storage = mount_points_unittest_scan_csv_ok,
};

static const struct mount_points_scan_ops mount_points_unittest_ops_volumes_partial_resolved = {
    .scan_volumes = mount_points_unittest_scan_volumes_partial_resolved,
    .scan_cluster_storage = mount_points_unittest_scan_csv_ok,
};

// An unresolvable ClusterStorage junction: the entry cannot be identified, but the enumeration
// completed, so absence elsewhere is still provable and eviction must stay enabled.
static struct mount_points_scan_status mount_points_unittest_scan_csv_junction(
    DICTIONARY *paths,
    DICTIONARY *excluded_devices __maybe_unused,
    DICTIONARY *volume_ids __maybe_unused,
    DICTIONARY *uncertain_paths,
    bool *device_mapping_complete __maybe_unused)
{
    mount_points_unittest_csv_scans++;
    dictionary_set(paths, "C:\\ClusterStorage\\Volume2", NULL, 0);
    uncertain_mount_point_add(uncertain_paths, "C:\\ClusterStorage\\Volume1", now_monotonic_usec());
    return (struct mount_points_scan_status){ .started = true, .complete = false, .eviction_safe = true };
}

static const struct mount_points_scan_ops mount_points_unittest_ops_csv_junction = {
    .scan_volumes = mount_points_unittest_scan_volumes_ok,
    .scan_cluster_storage = mount_points_unittest_scan_csv_junction,
};

static const struct mount_points_scan_ops mount_points_unittest_ops_csv_fail = {
    .scan_volumes = mount_points_unittest_scan_volumes_ok,
    .scan_cluster_storage = mount_points_unittest_scan_csv_fail,
};

static bool mount_points_unittest_has(DICTIONARY *paths, const char *name)
{
    return mount_points_contains(paths, name);
}

static int mount_points_unittest_expect(const char *what, bool condition)
{
    if (condition)
        return 0;

    fprintf(stderr, "perflib storage unittest: %s\n", what);
    return 1;
}

static bool volume_space_unittest_ok(const char *name __maybe_unused, uint64_t *total, uint64_t *free)
{
    *total = UINT64_C(8) * GIGA_FACTOR;
    *free = UINT64_C(3) * GIGA_FACTOR;
    return true;
}

static int storage_helpers_unittest_run(void)
{
    int errors = 0;
    char path[128];

    strncpyz(path, "C:\\\\", sizeof(path) - 1);
    canonicalize_mount_path(path, sizeof(path));
    errors += mount_points_unittest_expect("mount paths are canonicalized", strcmp(path, "C:") == 0);

    char selected[128] = "C:\\mount";
    mount_points_choose_path(selected, sizeof(selected), "D:");
    errors += mount_points_unittest_expect("drive letters are preferred", strcmp(selected, "D:") == 0);
    mount_points_choose_path(selected, sizeof(selected), "C:");
    errors += mount_points_unittest_expect("drive-letter choice is deterministic", strcmp(selected, "C:") == 0);

    DICTIONARY *previous_devices = deviceMountPaths;
    deviceMountPaths = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_set(deviceMountPaths, "HarddiskVolume9", (void *)"E:", sizeof("E:"));
    char resolved[128];
    logical_disk_resolve_name("HarddiskVolume9", resolved, sizeof(resolved));
    errors += mount_points_unittest_expect("device names resolve to mount paths", strcmp(resolved, "E:") == 0);
    dictionary_destroy(deviceMountPaths);
    deviceMountPaths = previous_devices;

    DICTIONARY *previous_excluded_devices = excludedDeviceNames;
    excludedDeviceNames = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_set(excludedDeviceNames, "HarddiskVolume10", "HarddiskVolume10", sizeof("HarddiskVolume10"));
    errors += mount_points_unittest_expect(
        "fully excluded devices stay excluded by their bare name", logical_disk_is_excluded("HarddiskVolume10"));
    dictionary_destroy(excludedDeviceNames);
    excludedDeviceNames = previous_excluded_devices;

    wchar_t root[128];
    char root_utf8[128];
    bool truncated = false;
    errors += mount_points_unittest_expect(
        "drive roots convert to complete wide paths", volume_root_path_w("C:", root, _countof(root)));
    if (utf16_to_utf8(root_utf8, sizeof(root_utf8), root, -1, &truncated) > 0) {
        errors += mount_points_unittest_expect("drive root conversion is not truncated", !truncated);
        errors += mount_points_unittest_expect("drive roots receive a trailing separator", strcmp(root_utf8, "C:\\") == 0);
    }

    struct logical_disk d = { .last_collected = 42 };
    errors += mount_points_unittest_expect("duplicate chart guard recognizes current samples",
                                            logical_disk_collected_this_cycle(&d, 42));
    errors += mount_points_unittest_expect("duplicate chart guard rejects old samples",
                                            !logical_disk_collected_this_cycle(&d, 43));

    memset(&d, 0, sizeof(d));
    logical_disk_set_space(NULL, NULL, NULL, &d, "C:", volume_space_unittest_ok);
    errors += mount_points_unittest_expect("Win32 byte values use the GiB divisor", d.divisor == GIGA_FACTOR);
    errors += mount_points_unittest_expect("Win32 byte values preserve free bytes",
                                            d.percentDiskFree.current.Data == UINT64_C(3) * GIGA_FACTOR);

    return errors;
}

// A transient enumeration failure must not empty the registry: do_mount_points() would stop
// publishing the CSV instances, logical_disk_evict_stale() would obsolete their charts, and
// logical_disk_resolve_name() would fall back to bare device names - all of it recovering only a
// refresh interval later.
static int mount_points_unittest_run(void)
{
    DICTIONARY *previous_paths = mountPoints;
    DICTIONARY *previous_devices = deviceMountPaths;
    DICTIONARY *previous_volume_ids = mountPointVolumeIds;
    DICTIONARY *previous_uncertain_paths = uncertainMountPoints;
    DICTIONARY *previous_excluded_devices = excludedDeviceNames;
    usec_t previous_refresh_ut = mountPointsRefreshedUT;
    bool previous_refresh_success = mountPointsEvictionSafe;
    bool previous_primed = mountPointsPrimed;
    bool previous_device_mapping_incomplete = deviceMappingIncomplete;
    usec_t previous_cancel_log_ut = volume_space_last_cancel_log_ut;
    bool previous_warning_active = mountPointsDiscoveryWarningActive;
    usec_t now_ut = MOUNT_POINTS_REFRESH_EVERY_UT;
    int errors = 0;

    mountPoints = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    deviceMountPaths = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    mountPointVolumeIds = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    uncertainMountPoints = dictionary_create_advanced(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_FIXED_SIZE, NULL, sizeof(usec_t));
    excludedDeviceNames = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    mountPointsRefreshedUT = 0;
    mountPointsPrimed = false;
    deviceMappingIncomplete = false;
    volume_space_last_cancel_log_ut = 0;
    mount_points_unittest_volume_scans = 0;
    mount_points_unittest_csv_scans = 0;

    mount_points_refresh_with_ops(now_ut, &mount_points_unittest_ops_ok);
    errors += mount_points_unittest_expect(
        "a healthy scan must populate the registry", dictionary_entries(mountPoints) == 2);
    errors += mount_points_unittest_expect(
        "a healthy scan must map device names", dictionary_get(deviceMountPaths, "HarddiskVolume7") != NULL);

    now_ut += MOUNT_POINTS_REFRESH_EVERY_UT;
    mount_points_refresh_with_ops(now_ut, &mount_points_unittest_ops_volumes_fail);
    errors += mount_points_unittest_expect(
        "a failed volume scan must retain the uncertain previous entry", dictionary_entries(mountPoints) == 4);
    errors += mount_points_unittest_expect(
        "a failed volume scan must retain partial discoveries", mount_points_unittest_has(mountPoints, "E:"));
    errors += mount_points_unittest_expect(
        "a failed volume scan must retain the device map",
        dictionary_get(deviceMountPaths, "HarddiskVolume7") != NULL);
    errors += mount_points_unittest_expect(
        "fresh device mappings must win over retained mappings",
        strcmp(dictionary_get(deviceMountPaths, "HarddiskVolume9"), "E:") == 0);
    errors += mount_points_unittest_expect(
        "a failed volume must protect its retained mount path",
        mount_points_unittest_has(uncertainMountPoints, "C:"));
    errors += mount_points_unittest_expect(
        "a partial volume failure must not block eviction of known-absent paths", mountPointsEvictionSafe);

    now_ut += MOUNT_POINTS_REFRESH_EVERY_UT;
    mount_points_refresh_with_ops(now_ut, &mount_points_unittest_ops_volumes_partial_resolved);
    errors += mount_points_unittest_expect(
        "a path resolved during a partial refresh must clear its uncertainty",
        !mount_points_unittest_has(uncertainMountPoints, "C:"));
    errors += mount_points_unittest_expect(
        "a certain path absent from a later scan must age out",
        !mount_points_unittest_has(mountPoints, "E:") && !mount_points_unittest_has(mountPoints, "F:"));

    now_ut += MOUNT_POINTS_REFRESH_EVERY_UT;
    mount_points_refresh_with_ops(now_ut, &mount_points_unittest_ops_csv_fail);
    errors += mount_points_unittest_expect(
        "a ClusterStorage scan with no enumeration boundary must retain the previous registry",
        mount_points_unittest_has(mountPoints, "C:\\ClusterStorage\\Volume1"));
    errors += mount_points_unittest_expect(
        "a failed ClusterStorage scan must retain partial discoveries",
        mount_points_unittest_has(mountPoints, "C:\\ClusterStorage\\Volume2"));
    errors += mount_points_unittest_expect(
        "an incomplete ClusterStorage scan must block eviction", !mountPointsEvictionSafe);

    // a refresh inside the interval must not rescan at all, so an armed failure cannot be observed
    unsigned volume_scans_before_interval = mount_points_unittest_volume_scans;
    unsigned csv_scans_before_interval = mount_points_unittest_csv_scans;
    mount_points_refresh_with_ops(now_ut + 1, &mount_points_unittest_ops_volumes_fail);
    errors += mount_points_unittest_expect(
        "no volume rescan inside the refresh interval",
        mount_points_unittest_volume_scans == volume_scans_before_interval);
    errors += mount_points_unittest_expect(
        "no CSV rescan inside the refresh interval", mount_points_unittest_csv_scans == csv_scans_before_interval);

    unsigned volume_scans_before_recovery = mount_points_unittest_volume_scans;
    unsigned csv_scans_before_recovery = mount_points_unittest_csv_scans;
    now_ut += MOUNT_POINTS_REFRESH_EVERY_UT;
    mount_points_refresh_with_ops(now_ut, &mount_points_unittest_ops_ok);
    errors += mount_points_unittest_expect(
        "the registry must still refresh after a failure",
        dictionary_entries(mountPoints) == 2 &&
            mount_points_unittest_volume_scans == volume_scans_before_recovery + 1 &&
            mount_points_unittest_csv_scans == csv_scans_before_recovery + 1);

    now_ut += MOUNT_POINTS_REFRESH_EVERY_UT;
    mount_points_refresh_with_ops(now_ut, &mount_points_unittest_ops_csv_junction);
    errors += mount_points_unittest_expect(
        "an unresolvable junction must not freeze eviction for other volumes", mountPointsEvictionSafe);
    errors += mount_points_unittest_expect(
        "an unresolvable junction must keep its own path uncertain",
        mount_points_unittest_has(uncertainMountPoints, "C:\\ClusterStorage\\Volume1"));
    errors += mount_points_unittest_expect(
        "an unresolvable junction must still publish what the scan did discover",
        mount_points_unittest_has(mountPoints, "C:\\ClusterStorage\\Volume2"));

    dictionary_destroy(mountPoints);
    dictionary_destroy(deviceMountPaths);
    dictionary_destroy(mountPointVolumeIds);
    dictionary_destroy(uncertainMountPoints);
    mountPoints = previous_paths;
    deviceMountPaths = previous_devices;
    mountPointVolumeIds = previous_volume_ids;
    uncertainMountPoints = previous_uncertain_paths;
    dictionary_destroy(excludedDeviceNames);
    excludedDeviceNames = previous_excluded_devices;
    mountPointsRefreshedUT = previous_refresh_ut;
    mountPointsEvictionSafe = previous_refresh_success;
    mountPointsPrimed = previous_primed;
    deviceMappingIncomplete = previous_device_mapping_incomplete;
    volume_space_last_cancel_log_ut = previous_cancel_log_ut;
    mountPointsDiscoveryWarningActive = previous_warning_active;
    return errors;
}

static int mount_points_query_failure_unittest_run(void)
{
    DICTIONARY *previous_paths = mountPoints;
    DICTIONARY *previous_results = volume_space_results;
    DICTIONARY *previous_disks = logicalDisks;
    DICTIONARY *previous_cycle_results = volume_space_cycle_results;
    int errors = 0;

    mountPoints = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_set(mountPoints, "C:\\ClusterStorage\\Volume1", NULL, 0);
    volume_space_results = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct volume_space_result));
    struct volume_space_result failed = { .success = false };
    dictionary_set(volume_space_results, "C:\\ClusterStorage\\Volume1", &failed, sizeof(failed));
    logicalDisks = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct logical_disk));
    struct logical_disk *disk = dictionary_set(logicalDisks, "C:\\ClusterStorage\\Volume1", NULL, sizeof(*disk));
    disk->last_collected = 1;
    DICTIONARY *results = volume_space_results;
    volume_space_results = NULL;
    volume_space_cycle_results = NULL;

    errors += mount_points_unittest_expect(
        "a failed volume-space result keeps the producer usable", do_mount_points(results, 1, 2));
    dictionary_destroy(results);
    errors += mount_points_unittest_expect("the first failure is retained", disk->space_failed_since == 2);
    errors += mount_points_unittest_expect(
        "a transient failure does not evict the volume",
        !logical_disk_should_evict(disk, "C:\\ClusterStorage\\Volume1", 2, true));

    results = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct volume_space_result));
    dictionary_set(results, "C:\\ClusterStorage\\Volume1", &failed, sizeof(failed));
    errors += mount_points_unittest_expect(
        "the second failure is retained", do_mount_points(results, 1, 2 + MOUNT_POINTS_REFRESH_EVERY_UT));
    dictionary_destroy(results);
    errors += mount_points_unittest_expect(
        "the second failure keeps its original timestamp", disk->space_failed_since == 2);

    results = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct volume_space_result));
    dictionary_set(results, "C:\\ClusterStorage\\Volume1", &failed, sizeof(failed));
    errors += mount_points_unittest_expect(
        "the grace limit is reached",
        do_mount_points(results, 1, 2 + SPACE_FAILURE_GRACE_UT));
    dictionary_destroy(results);
    errors += mount_points_unittest_expect(
        "a persistent failure becomes evictable",
        logical_disk_should_evict(disk, "C:\\ClusterStorage\\Volume1", 2 + SPACE_FAILURE_GRACE_UT, true));

    // A Perflib sample after the failure restarts the grace period, so omitting the volume for a single
    // later cycle must not evict it.
    logical_disk_mark_perflib_collected(disk, 2 + SPACE_FAILURE_GRACE_UT);
    errors += mount_points_unittest_expect(
        "a Perflib sample clears the space-query failure age", disk->space_failed_since == 0);
    errors += mount_points_unittest_expect(
        "a single missed Perflib cycle after recovery does not evict the volume",
        !logical_disk_should_evict(
            disk, "C:\\ClusterStorage\\Volume1", 2 + SPACE_FAILURE_GRACE_UT + MOUNT_POINTS_REFRESH_EVERY_UT, true));

    dictionary_destroy(mountPoints);
    dictionary_destroy(logicalDisks);
    mountPoints = previous_paths;
    logicalDisks = previous_disks;
    volume_space_results = previous_results;
    volume_space_cycle_results = previous_cycle_results;
    return errors;
}

// An incomplete refresh carries previous bare-device exclusions forward, but never for a device the
// new scan mapped to a path: Windows may have reused that device number for another volume.
static int mount_points_excluded_carry_unittest_run(void)
{
    DICTIONARY *previous_paths = mountPoints;
    DICTIONARY *previous_devices = deviceMountPaths;
    DICTIONARY *previous_volume_ids = mountPointVolumeIds;
    DICTIONARY *previous_uncertain_paths = uncertainMountPoints;
    DICTIONARY *previous_excluded_devices = excludedDeviceNames;
    bool previous_refresh_success = mountPointsEvictionSafe;
    bool previous_primed = mountPointsPrimed;
    bool previous_device_mapping_incomplete = deviceMappingIncomplete;
    bool previous_warning_active = mountPointsDiscoveryWarningActive;
    int errors = 0;

    mountPoints = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    deviceMountPaths = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    mountPointVolumeIds = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    uncertainMountPoints = dictionary_create_advanced(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_FIXED_SIZE, NULL, sizeof(usec_t));
    excludedDeviceNames = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_set(excludedDeviceNames, "HarddiskVolume10", "HarddiskVolume10", sizeof("HarddiskVolume10"));
    dictionary_set(excludedDeviceNames, "HarddiskVolume11", "HarddiskVolume11", sizeof("HarddiskVolume11"));

    struct mount_points_snapshot *snapshot = callocz(1, sizeof(*snapshot));
    snapshot->paths = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->devices = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->excluded_devices = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->volume_ids = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->failed_volume_ids = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    snapshot->uncertain_paths = dictionary_create_advanced(
        DICT_OPTION_SINGLE_THREADED | DICT_OPTION_FIXED_SIZE, NULL, sizeof(usec_t));
    snapshot->device_mapping_complete = true;
    snapshot->volumes = (struct mount_points_scan_status){ .started = true, .complete = false, .eviction_safe = false };
    snapshot->cluster = (struct mount_points_scan_status){ .started = true, .complete = true, .eviction_safe = true };
    dictionary_set(snapshot->paths, "F:", NULL, 0);
    dictionary_set(snapshot->volume_ids, "F:", "Volume{f}", sizeof("Volume{f}"));
    dictionary_set(snapshot->devices, "HarddiskVolume10", "F:", sizeof("F:"));

    mount_points_publish_snapshot(snapshot);
    errors += mount_points_unittest_expect(
        "a device mapped by the new scan drops its previous exclusion",
        !logical_disk_is_excluded("HarddiskVolume10"));
    errors += mount_points_unittest_expect(
        "an unmapped device keeps its previous exclusion during an incomplete refresh",
        logical_disk_is_excluded("HarddiskVolume11"));

    dictionary_destroy(mountPoints);
    dictionary_destroy(deviceMountPaths);
    dictionary_destroy(mountPointVolumeIds);
    dictionary_destroy(uncertainMountPoints);
    dictionary_destroy(excludedDeviceNames);
    mountPoints = previous_paths;
    deviceMountPaths = previous_devices;
    mountPointVolumeIds = previous_volume_ids;
    uncertainMountPoints = previous_uncertain_paths;
    excludedDeviceNames = previous_excluded_devices;
    mountPointsEvictionSafe = previous_refresh_success;
    mountPointsPrimed = previous_primed;
    deviceMappingIncomplete = previous_device_mapping_incomplete;
    mountPointsDiscoveryWarningActive = previous_warning_active;
    return errors;
}

static int volume_space_result_unittest_run(void)
{
    DICTIONARY *previous_results = volume_space_results;
    DICTIONARY *previous_generations = volume_space_latest_generation;
    int errors = 0;

    // This helper is normally called with volume_space_mutex held. The unit test is single-threaded.
    volume_space_results = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct volume_space_result));
    volume_space_latest_generation = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(uint64_t));

    uint64_t generation = 7;
    dictionary_set(volume_space_latest_generation, "C:\\ClusterStorage\\Volume1", &generation, sizeof(generation));

    struct volume_space_result timeout = {
        .generation = generation,
        .success = false,
    };
    volume_space_publish_result_locked("C:\\ClusterStorage\\Volume1", &timeout);
    struct volume_space_result *published =
        dictionary_get(volume_space_results, "C:\\ClusterStorage\\Volume1");
    errors += mount_points_unittest_expect(
        "a timeout publishes a failed volume-space result", published && !published->success);

    struct volume_space_result recovered = {
        .generation = generation,
        .success = true,
        .total_bytes = UINT64_C(100),
        .free_bytes = UINT64_C(40),
    };
    volume_space_publish_result_locked("C:\\ClusterStorage\\Volume1", &recovered);
    published = dictionary_get(volume_space_results, "C:\\ClusterStorage\\Volume1");
    errors += mount_points_unittest_expect(
        "a real result replaces the synthetic timeout failure", published && published->success &&
            published->total_bytes == UINT64_C(100));

    struct volume_space_result stale = {
        .generation = generation - 1,
        .success = false,
    };
    volume_space_publish_result_locked("C:\\ClusterStorage\\Volume1", &stale);
    published = dictionary_get(volume_space_results, "C:\\ClusterStorage\\Volume1");
    errors += mount_points_unittest_expect(
        "a stale result cannot replace recovered data", published && published->success);

    dictionary_destroy(volume_space_results);
    dictionary_destroy(volume_space_latest_generation);
    volume_space_results = previous_results;
    volume_space_latest_generation = previous_generations;
    return errors;
}

static int logical_disk_metadata_unittest_run(void)
{
    int errors = 0;
    struct logical_disk d = {0};
    usec_t now_ut = 1000000;

    // Optical drive type is retained even when metadata collection is partial
    struct volume_space_result optical_res = {
        .metadata_attempted = true,
        .metadata_success = false,
        .drive_type = 5, /* DRIVE_CDROM */
    };
    logical_disk_apply_metadata(&d, &optical_res, now_ut);
    errors += mount_points_unittest_expect(
        "optical drive type is retained even when metadata_success is false",
        d.DriveType == 5);

    // Read-only state is retained when readonly_known is true despite metadata_success false
    struct logical_disk d_ro = {0};
    struct volume_space_result ro_res = {
        .metadata_attempted = true,
        .metadata_success = false,
        .readonly = true,
        .readonly_known = true,
    };
    logical_disk_apply_metadata(&d_ro, &ro_res, now_ut);
    errors += mount_points_unittest_expect(
        "read-only flag is retained when readonly_known is true despite metadata_success false",
        d_ro.readonly && d_ro.readonly_known);

    // Successful metadata marks collected_metadata and readonly_known
    struct logical_disk d_success = {0};
    struct volume_space_result full_res = {
        .metadata_attempted = true,
        .metadata_success = true,
        .serial_number = 0x1234,
        .readonly = true,
        .readonly_known = true,
        .filesystem = "ntfs",
    };
    logical_disk_apply_metadata(&d_success, &full_res, now_ut);
    errors += mount_points_unittest_expect(
        "successful metadata marks collected_metadata and readonly_known",
        d_success.collected_metadata && d_success.readonly_known && d_success.readonly);
    string_freez(d_success.filesystem);

    // Chart suppression predicate tests
    struct logical_disk optical_disk = { .DriveType = 5 /* DRIVE_CDROM */ };
    errors += mount_points_unittest_expect(
        "optical disk space chart is skipped",
        logical_disk_space_chart_skipped(&optical_disk));

    struct logical_disk known_ro_disk = { .DriveType = 3, .readonly = true, .readonly_known = true };
    errors += mount_points_unittest_expect(
        "known read-only disk space chart is skipped",
        logical_disk_space_chart_skipped(&known_ro_disk));

    struct logical_disk unknown_ro_disk = { .DriveType = 3, .readonly = true, .readonly_known = false };
    errors += mount_points_unittest_expect(
        "unknown read-only disk space chart is not skipped",
        !logical_disk_space_chart_skipped(&unknown_ro_disk));

    struct logical_disk rw_disk = { .DriveType = 3, .readonly = false, .readonly_known = true };
    errors += mount_points_unittest_expect(
        "writable disk space chart is not skipped",
        !logical_disk_space_chart_skipped(&rw_disk));

    errors += mount_points_unittest_expect(
        "NULL logical disk pointer does not skip space chart",
        !logical_disk_space_chart_skipped(NULL));

    // Volume replacement and serial number change tests
    struct logical_disk d_replace = {
        .collected_metadata = true,
        .SerialNumber = 0x1111,
        .readonly = true,
        .readonly_known = true,
    };
    struct volume_space_result new_vol_res = {
        .metadata_attempted = true,
        .metadata_success = true,
        .serial_number = 0x2222,
        .readonly = false,
        .readonly_known = true,
        .filesystem = "fat32",
    };
    logical_disk_apply_metadata(&d_replace, &new_vol_res, now_ut);
    errors += mount_points_unittest_expect(
        "volume serial number change updates serial number and read-only state",
        d_replace.SerialNumber == 0x2222 && !d_replace.readonly && d_replace.readonly_known);
    errors += mount_points_unittest_expect(
        "replaced writable volume is no longer skipped",
        !logical_disk_space_chart_skipped(&d_replace));
    string_freez(d_replace.filesystem);

    // Volume identity snapshot invalidation test
    DICTIONARY *prev_vids = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    DICTIONARY *new_vids = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_set(prev_vids, "E:", "Volume{old}", sizeof("Volume{old}"));
    dictionary_set(new_vids, "E:", "Volume{new}", sizeof("Volume{new}"));

    DICTIONARY *saved_disks = logicalDisks;
    DICTIONARY *saved_vsr = volume_space_results;
    DICTIONARY *saved_vlg = volume_space_latest_generation;

    logicalDisks = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct logical_disk));
    struct logical_disk *tracked =
        dictionary_set(logicalDisks, "E:", NULL, sizeof(*tracked));
    tracked->collected_metadata = true;
    tracked->readonly = true;
    tracked->readonly_known = true;
    tracked->DriveType = 5;

    volume_space_results = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct volume_space_result));
    struct volume_space_result stale_res = { .success = true, .readonly = true };
    dictionary_set(volume_space_results, "E:", &stale_res, sizeof(stale_res));

    volume_space_latest_generation = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(uint64_t));
    uint64_t stale_gen = 10;
    dictionary_set(volume_space_latest_generation, "E:", &stale_gen, sizeof(stale_gen));

    logical_disks_invalidate_changed_volumes(prev_vids, new_vids);
    errors += mount_points_unittest_expect(
        "changed volume identity invalidates logical disk cached metadata",
        !tracked->collected_metadata && !tracked->readonly && !tracked->readonly_known);
    errors += mount_points_unittest_expect(
        "changed volume identity discards published space results for path",
        dictionary_get(volume_space_results, "E:") == NULL);
    errors += mount_points_unittest_expect(
        "changed volume identity discards in-flight generation for path",
        dictionary_get(volume_space_latest_generation, "E:") == NULL);

    dictionary_destroy(volume_space_results);
    dictionary_destroy(volume_space_latest_generation);
    volume_space_results = saved_vsr;
    volume_space_latest_generation = saved_vlg;
    dictionary_destroy(logicalDisks);
    logicalDisks = saved_disks;
    dictionary_destroy(prev_vids);
    dictionary_destroy(new_vids);

    // Space-query recovery retains readonly_known while invalidating collected_metadata
    struct logical_disk d_recov = {
        .collected_metadata = true,
        .readonly = true,
        .readonly_known = true,
        .space_failed_since = 500000,
    };
    logical_disk_handle_space_recovery(&d_recov);
    errors += mount_points_unittest_expect(
        "space query recovery retains readonly_known to prevent false alerts",
        !d_recov.collected_metadata && d_recov.readonly_known && d_recov.readonly);
    errors += mount_points_unittest_expect(
        "space query recovering read-only volume remains skipped",
        logical_disk_space_chart_skipped(&d_recov));

    // Production do_mount_points recovery path exercises state transition and suppression
    DICTIONARY *saved_mp = mountPoints;
    DICTIONARY *saved_ld = logicalDisks;
    mountPoints = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    dictionary_set(mountPoints, "R:", NULL, 0);

    logicalDisks = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE,
        NULL, sizeof(struct logical_disk));
    struct logical_disk *mp_recov =
        dictionary_set(logicalDisks, "R:", NULL, sizeof(*mp_recov));
    mp_recov->collected_metadata = true;
    mp_recov->readonly = true;
    mp_recov->readonly_known = true;
    mp_recov->space_failed_since = 500000;

    DICTIONARY *recov_results = dictionary_create_advanced(
        DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct volume_space_result));
    struct volume_space_result ok_res = {
        .success = true,
        .total_bytes = 1000,
        .free_bytes = 500,
    };
    dictionary_set(recov_results, "R:", &ok_res, sizeof(ok_res));

    do_mount_points(recov_results, 1, 600000);
    mp_recov = dictionary_get(logicalDisks, "R:");
    errors += mount_points_unittest_expect(
        "do_mount_points recovery resets space_failed_since",
        mp_recov && mp_recov->space_failed_since == 0);
    errors += mount_points_unittest_expect(
        "do_mount_points recovery keeps readonly_known and clears metadata",
        mp_recov && !mp_recov->collected_metadata && mp_recov->readonly_known &&
            mp_recov->readonly);
    errors += mount_points_unittest_expect(
        "do_mount_points recovering read-only volume remains skipped",
        logical_disk_space_chart_skipped(mp_recov));

    dictionary_destroy(recov_results);
    dictionary_destroy(mountPoints);
    dictionary_destroy(logicalDisks);
    mountPoints = saved_mp;
    logicalDisks = saved_ld;

    return errors;
}

static int physical_disk_wmi_unittest_run(void);

// --------------------------------------------------------------------------------------------------------------------
// storage_worker_pool unittest
//
// Fake workers stand for the Windows calls: each takes a job and blocks until the test releases it, or for at most
// STORAGE_WORKER_POOL_UT_CALL_MS, so a reclaim that joins a worker still in its call fails the test instead of
// hanging it. The pool clock is the test's, so which calls are expired is decided by the test, and the I/O
// cancellation is recorded instead of issued. Only a multi-second stall of the test thread could disturb it. Not covered here: a replacement that fails to start, a shutdown join
// that times out, and the volume-space and discovery hooks themselves (the live pools use them).

#define STORAGE_WORKER_POOL_UT_SLOTS 4
#define STORAGE_WORKER_POOL_UT_TIMEOUT_UT (10 * USEC_PER_SEC)
#define STORAGE_WORKER_POOL_UT_WAIT_MS 5000
#define STORAGE_WORKER_POOL_UT_CALL_MS 20000

static struct {
    netdata_mutex_t mutex;
    netdata_cond_t cond;
    usec_t now_ut;
    bool stop;
    size_t jobs;
    bool release[STORAGE_WORKER_POOL_UT_SLOTS];
    bool result_unread[STORAGE_WORKER_POOL_UT_SLOTS];
    size_t expired;
    size_t reclaimed;
    size_t reserved;
    size_t cancels;
    HANDLE cancelled[8];
} storage_worker_pool_ut;

static struct storage_worker_slot storage_worker_pool_ut_slots[STORAGE_WORKER_POOL_UT_SLOTS];

static void storage_worker_pool_ut_worker(void *ptr);

static usec_t storage_worker_pool_ut_now(void)
{
    return storage_worker_pool_ut.now_ut;
}

// Called with the pool mutex held, like CancelSynchronousIo() in the live pools.
static BOOL WINAPI storage_worker_pool_ut_cancel_io(HANDLE thread)
{
    if (storage_worker_pool_ut.cancels < _countof(storage_worker_pool_ut.cancelled))
        storage_worker_pool_ut.cancelled[storage_worker_pool_ut.cancels] = thread;
    storage_worker_pool_ut.cancels++;
    return TRUE;
}

// Whether the I/O of slot 'i' was the n-th cancellation.
static bool storage_worker_pool_ut_cancelled(size_t n, size_t i)
{
    netdata_mutex_lock(&storage_worker_pool_ut.mutex);
    bool ok = n < storage_worker_pool_ut.cancels && n < _countof(storage_worker_pool_ut.cancelled) &&
              storage_worker_pool_ut_slots[i].handle && storage_worker_pool_ut.cancelled[n] == storage_worker_pool_ut_slots[i].handle;
    netdata_mutex_unlock(&storage_worker_pool_ut.mutex);
    return ok;
}

static bool storage_worker_pool_ut_can_reclaim_locked(size_t i)
{
    return !storage_worker_pool_ut.result_unread[i];
}

static void storage_worker_pool_ut_reclaimed_locked(size_t i __maybe_unused)
{
    storage_worker_pool_ut.reclaimed++;
}

static void storage_worker_pool_ut_expired_locked(size_t i __maybe_unused, usec_t now_ut __maybe_unused)
{
    storage_worker_pool_ut.expired++;
}

static void storage_worker_pool_ut_reserved_locked(void)
{
    storage_worker_pool_ut.reserved++;
}

static struct storage_worker_pool storage_worker_pool_ut_pool = {
    .kind = "unittest",
    .thread_tag = "WIN[storage pool ut]",
    .worker_name = NULL,
    .worker = storage_worker_pool_ut_worker,
    .timeout_ut = STORAGE_WORKER_POOL_UT_TIMEOUT_UT,
    .mutex = &storage_worker_pool_ut.mutex,
    .now_ut = storage_worker_pool_ut_now,
    .cancel_io = storage_worker_pool_ut_cancel_io,
    .slots = storage_worker_pool_ut_slots,
    .can_reclaim_locked = storage_worker_pool_ut_can_reclaim_locked,
    .reclaimed_locked = storage_worker_pool_ut_reclaimed_locked,
    .expired_locked = storage_worker_pool_ut_expired_locked,
    .replacement_reserved_locked = storage_worker_pool_ut_reserved_locked,
};

static void storage_worker_pool_ut_worker(void *ptr)
{
    size_t i = (size_t)(uintptr_t)ptr;
    struct storage_worker_pool *pool = &storage_worker_pool_ut_pool;
    struct storage_worker_slot *slot = &pool->slots[i];
    DWORD previous_error_mode = storage_worker_enter(pool, i);

    netdata_mutex_lock(pool->mutex);
    while (true) {
        while (!storage_worker_pool_ut.stop && !slot->retired && !storage_worker_pool_ut.jobs)
            netdata_cond_wait(&storage_worker_pool_ut.cond, pool->mutex);
        if (storage_worker_pool_ut.stop || slot->retired)
            break;

        storage_worker_pool_ut.jobs--;
        storage_worker_pool_ut.release[i] = false;
        storage_worker_begin_locked(pool, i);

        // the blocking call, bounded so that a premature join cannot hang the test
        usec_t deadline_ut = now_monotonic_usec() + STORAGE_WORKER_POOL_UT_CALL_MS * USEC_PER_MS;
        while (!storage_worker_pool_ut.stop && !storage_worker_pool_ut.release[i] && now_monotonic_usec() < deadline_ut)
            netdata_cond_timedwait(&storage_worker_pool_ut.cond, pool->mutex, 100 * NSEC_PER_MSEC);

        storage_worker_end_locked(pool, i);
    }
    netdata_mutex_unlock(pool->mutex);

    storage_worker_exit(pool, i, previous_error_mode);
}

// Waits until every started worker runs and has published its thread handle.
static bool storage_worker_pool_ut_wait_entered(void)
{
    struct storage_worker_pool *pool = &storage_worker_pool_ut_pool;
    usec_t deadline_ut = now_monotonic_usec() + STORAGE_WORKER_POOL_UT_WAIT_MS * USEC_PER_MS;
    while (true) {
        bool timed_out = now_monotonic_usec() >= deadline_ut;
        bool entered = true;
        netdata_mutex_lock(pool->mutex);
        for (size_t i = 0; i < pool->slot_count; i++)
            if (pool->slots[i].thread && !pool->slots[i].handle)
                entered = false;
        netdata_mutex_unlock(pool->mutex);
        if (entered || timed_out)
            return entered;
        Sleep(1);
    }
}

// Waits until slot 'i' (or 'or_i') is running a job.
static bool storage_worker_pool_ut_wait_busy2(size_t i, size_t or_i)
{
    struct storage_worker_pool *pool = &storage_worker_pool_ut_pool;
    usec_t deadline_ut = now_monotonic_usec() + STORAGE_WORKER_POOL_UT_WAIT_MS * USEC_PER_MS;
    while (true) {
        bool timed_out = now_monotonic_usec() >= deadline_ut;
        netdata_mutex_lock(pool->mutex);
        bool busy = pool->slots[i].busy || pool->slots[or_i].busy;
        netdata_mutex_unlock(pool->mutex);
        if (busy || timed_out)
            return busy;
        Sleep(1);
    }
}

static bool storage_worker_pool_ut_wait_busy(size_t i)
{
    return storage_worker_pool_ut_wait_busy2(i, i);
}

static usec_t storage_worker_pool_ut_started_ut(size_t i)
{
    netdata_mutex_lock(&storage_worker_pool_ut.mutex);
    usec_t started_ut = storage_worker_pool_ut_slots[i].started_ut;
    netdata_mutex_unlock(&storage_worker_pool_ut.mutex);
    return started_ut;
}

static bool storage_worker_pool_ut_wait_finished(size_t i)
{
    usec_t deadline_ut = now_monotonic_usec() + STORAGE_WORKER_POOL_UT_WAIT_MS * USEC_PER_MS;
    while (true) {
        bool timed_out = now_monotonic_usec() >= deadline_ut;
        if (InterlockedCompareExchange(&storage_worker_pool_ut_pool.slots[i].finished, 1, 1))
            return true;
        if (timed_out)
            return false;
        Sleep(1);
    }
}

static void storage_worker_pool_ut_post(size_t jobs, int release_slot)
{
    netdata_mutex_lock(&storage_worker_pool_ut.mutex);
    storage_worker_pool_ut.jobs += jobs;
    if (release_slot >= 0)
        storage_worker_pool_ut.release[release_slot] = true;
    netdata_cond_broadcast(&storage_worker_pool_ut.cond);
    netdata_mutex_unlock(&storage_worker_pool_ut.mutex);
}

// Expiry passes join retired workers, so one that joins a worker still in its call takes the bounded wait.
static void storage_worker_pool_ut_cancel_expired(int *errors, const char *scenario)
{
    usec_t started_ut = now_monotonic_usec();
    storage_worker_pool_cancel_expired(&storage_worker_pool_ut_pool);
    if (now_monotonic_usec() - started_ut >= STORAGE_WORKER_POOL_UT_CALL_MS * USEC_PER_MS / 2) {
        fprintf(stderr, "perflib storage unittest: %s: an expiry pass joined a worker still in its call\n", scenario);
        (*errors)++;
    }
}

static void storage_worker_pool_ut_begin(size_t workers, size_t slot_count)
{
    storage_worker_pool_ut.now_ut = 1000 * USEC_PER_SEC;
    storage_worker_pool_ut.stop = false;
    storage_worker_pool_ut.jobs = 0;
    memset(storage_worker_pool_ut.release, 0, sizeof(storage_worker_pool_ut.release));
    memset(storage_worker_pool_ut.result_unread, 0, sizeof(storage_worker_pool_ut.result_unread));
    storage_worker_pool_ut.expired = 0;
    storage_worker_pool_ut.reclaimed = 0;
    storage_worker_pool_ut.reserved = 0;
    storage_worker_pool_ut.cancels = 0;
    memset(storage_worker_pool_ut.cancelled, 0, sizeof(storage_worker_pool_ut.cancelled));

    storage_worker_pool_ut_pool.workers = workers;
    storage_worker_pool_ut_pool.slot_count = slot_count;
    storage_worker_pool_reset(&storage_worker_pool_ut_pool);
}

// Stops and joins every worker. False when one could not be joined: its state must then be left alone.
static bool storage_worker_pool_ut_end(int *errors, const char *scenario)
{
    char what[160];
    snprintfz(what, sizeof(what), "%s: every started worker publishes its thread handle", scenario);
    *errors += mount_points_unittest_expect(what, storage_worker_pool_ut_wait_entered());

    netdata_mutex_lock(&storage_worker_pool_ut.mutex);
    storage_worker_pool_ut.stop = true;
    netdata_cond_broadcast(&storage_worker_pool_ut.cond);
    netdata_mutex_unlock(&storage_worker_pool_ut.mutex);

    storage_worker_pool_signal_cancel(&storage_worker_pool_ut_pool);
    bool joined = storage_worker_pool_join(&storage_worker_pool_ut_pool);
    for (size_t i = 0; i < storage_worker_pool_ut_pool.slot_count; i++)
        joined = joined && !storage_worker_pool_ut_pool.slots[i].thread && !storage_worker_pool_ut_pool.slots[i].handle;

    snprintfz(what, sizeof(what), "%s: every slot is joined at shutdown", scenario);
    *errors += mount_points_unittest_expect(what, joined);
    return joined;
}

#define POOL_UT_EXPECT(what, condition) (errors += mount_points_unittest_expect((what), (condition)))
#define POOL_UT_REQUIRE(what, condition)                                                                               \
    do {                                                                                                               \
        if (mount_points_unittest_expect((what), (condition))) {                                                       \
            errors++;                                                                                                  \
            goto teardown;                                                                                             \
        }                                                                                                              \
    } while (0)

// 1 worker, room for 1 replacement: expiry, quarantine, replacement, result-gated reclaim
static int storage_worker_pool_ut_one_worker(bool *joined)
{
    const char *scenario = "one worker";
    int errors = 0;
    struct storage_worker_pool *pool = &storage_worker_pool_ut_pool;
    struct storage_worker_slot *s = storage_worker_pool_ut_slots;

    storage_worker_pool_ut_begin(1, 2);
    POOL_UT_REQUIRE("pool starts its configured width", storage_worker_pool_start_initial(pool) == 1);
    POOL_UT_EXPECT("only the configured width runs", s[0].thread && !s[1].thread);
    storage_worker_pool_ut_post(1, -1);
    POOL_UT_REQUIRE("worker takes the job", storage_worker_pool_ut_wait_busy(0));

    storage_worker_pool_ut.now_ut = storage_worker_pool_ut_started_ut(0) + STORAGE_WORKER_POOL_UT_TIMEOUT_UT - 1;
    storage_worker_pool_ut_cancel_expired(&errors, scenario);
    POOL_UT_EXPECT(
        "a call within the timeout is left alone",
        !s[0].retired && !s[0].cancel_requested && !storage_worker_pool_ut.expired && !storage_worker_pool_ut.cancels);

    storage_worker_pool_ut.now_ut += 1;
    storage_worker_pool_ut_cancel_expired(&errors, scenario);
    POOL_UT_EXPECT(
        "an expired call is cancelled and retired",
        s[0].retired && s[0].cancel_requested && storage_worker_pool_ut.expired == 1);
    POOL_UT_EXPECT(
        "the expired worker's own I/O is cancelled, once",
        storage_worker_pool_ut_cancelled(0, 0) && storage_worker_pool_ut.cancels == 1);
    POOL_UT_EXPECT(
        "a free slot replaces the retired one", s[1].thread && !s[1].retired && storage_worker_pool_ut.reserved == 1);
    POOL_UT_EXPECT("the pool stays available", storage_worker_pool_available(pool));

    storage_worker_pool_ut_cancel_expired(&errors, scenario);
    POOL_UT_EXPECT(
        "a retired slot expires only once and is not joined while in its call",
        s[0].thread && storage_worker_pool_ut.expired == 1 && storage_worker_pool_ut.reserved == 1 &&
            !storage_worker_pool_ut.reclaimed);

    netdata_mutex_lock(pool->mutex);
    storage_worker_pool_ut.result_unread[0] = true;
    netdata_mutex_unlock(pool->mutex);
    storage_worker_pool_ut_post(0, 0);
    POOL_UT_REQUIRE("the retired worker exits once its call returns", storage_worker_pool_ut_wait_finished(0));
    storage_worker_pool_ut_cancel_expired(&errors, scenario);
    POOL_UT_EXPECT(
        "a retired slot with an unread result is not reclaimed", s[0].thread && !storage_worker_pool_ut.reclaimed);

    netdata_mutex_lock(pool->mutex);
    storage_worker_pool_ut.result_unread[0] = false;
    netdata_mutex_unlock(pool->mutex);
    storage_worker_pool_ut_cancel_expired(&errors, scenario);
    POOL_UT_EXPECT(
        "a finished retired slot is reclaimed", !s[0].thread && !s[0].retired && storage_worker_pool_ut.reclaimed == 1);
    POOL_UT_EXPECT("a full-width pool does not restart a reclaimed slot", !s[0].thread && s[1].thread);

teardown:
    *joined = storage_worker_pool_ut_end(&errors, scenario);
    return errors;
}

// 2 workers, no spare slot: both expire at once, nothing replaces them, reclaim restores the width
static int storage_worker_pool_ut_no_spare(bool *joined)
{
    const char *scenario = "no spare slot";
    int errors = 0;
    struct storage_worker_pool *pool = &storage_worker_pool_ut_pool;
    struct storage_worker_slot *s = storage_worker_pool_ut_slots;

    storage_worker_pool_ut_begin(2, 2);
    POOL_UT_REQUIRE("pool starts two workers", storage_worker_pool_start_initial(pool) == 2);
    storage_worker_pool_ut_post(2, -1);
    POOL_UT_REQUIRE(
        "both workers take a job", storage_worker_pool_ut_wait_busy(0) && storage_worker_pool_ut_wait_busy(1));
    storage_worker_pool_ut.now_ut += STORAGE_WORKER_POOL_UT_TIMEOUT_UT;
    storage_worker_pool_ut_cancel_expired(&errors, scenario);
    POOL_UT_EXPECT(
        "simultaneous expiries retire both slots", s[0].retired && s[1].retired && storage_worker_pool_ut.expired == 2);
    POOL_UT_EXPECT(
        "each expired worker's I/O is cancelled",
        storage_worker_pool_ut_cancelled(0, 0) && storage_worker_pool_ut_cancelled(1, 1) && storage_worker_pool_ut.cancels == 2);
    POOL_UT_EXPECT(
        "without a free slot no replacement is reserved",
        !storage_worker_pool_ut.reserved && !storage_worker_pool_available(pool));
    storage_worker_pool_ut_post(0, 0);
    storage_worker_pool_ut_post(0, 1);
    POOL_UT_REQUIRE(
        "both retired workers exit", storage_worker_pool_ut_wait_finished(0) && storage_worker_pool_ut_wait_finished(1));
    storage_worker_pool_ut_cancel_expired(&errors, scenario);
    POOL_UT_EXPECT(
        "reclaim restarts slots up to the configured width",
        storage_worker_pool_ut.reclaimed == 2 && s[0].thread && !s[0].retired && s[1].thread && !s[1].retired);

teardown:
    *joined = storage_worker_pool_ut_end(&errors, scenario);
    return errors;
}

// 2 workers, 2 spare slots: simultaneous expiries reserve distinct replacements; shutdown joins workers in a call
static int storage_worker_pool_ut_spare_slots(bool *joined)
{
    const char *scenario = "spare slots";
    int errors = 0;
    struct storage_worker_pool *pool = &storage_worker_pool_ut_pool;
    struct storage_worker_slot *s = storage_worker_pool_ut_slots;

    storage_worker_pool_ut_begin(2, 4);
    POOL_UT_REQUIRE("pool starts two workers of four slots", storage_worker_pool_start_initial(pool) == 2);
    storage_worker_pool_ut_post(2, -1);
    POOL_UT_REQUIRE(
        "both workers take a job", storage_worker_pool_ut_wait_busy(0) && storage_worker_pool_ut_wait_busy(1));
    storage_worker_pool_ut.now_ut += STORAGE_WORKER_POOL_UT_TIMEOUT_UT;
    storage_worker_pool_ut_cancel_expired(&errors, scenario);
    POOL_UT_EXPECT(
        "each expiry reserves its own replacement",
        storage_worker_pool_ut.reserved == 2 && s[2].thread && s[3].thread && !s[2].retired && !s[3].retired);
    storage_worker_pool_ut_post(1, -1);
    POOL_UT_EXPECT("a replacement takes new work", storage_worker_pool_ut_wait_busy2(2, 3));

teardown:
    *joined = storage_worker_pool_ut_end(&errors, scenario);
    return errors;
}

#undef POOL_UT_EXPECT
#undef POOL_UT_REQUIRE

static int storage_worker_pool_unittest_run(void)
{
    int (*scenarios[])(bool *) = {
        storage_worker_pool_ut_one_worker,
        storage_worker_pool_ut_no_spare,
        storage_worker_pool_ut_spare_slots,
    };
    int errors = 0;
    bool joined = true;

    netdata_mutex_init(&storage_worker_pool_ut.mutex);
    netdata_cond_init(&storage_worker_pool_ut.cond);

    for (size_t i = 0; i < _countof(scenarios) && joined; i++)
        errors += scenarios[i](&joined);

    // a worker that could not be joined may still use them
    if (joined) {
        netdata_cond_destroy(&storage_worker_pool_ut.cond);
        netdata_mutex_destroy(&storage_worker_pool_ut.mutex);
    }
    return errors;
}

int perflib_storage_unittest(void)
{
    int errors = 0;

    errors += storage_helpers_unittest_run();
    errors += logical_disk_chart_id_unittest_run();
    errors += logical_disk_unittest_run("*AssuredRecoveryTemp*", 1, "C:", NULL);
    errors += logical_disk_unittest_run(NULL, 2, "C:", "Z:\\ASSUREDRECOVERYTEMP\\volume");
    errors += volume_space_result_unittest_run();
    errors += logical_disk_metadata_unittest_run();
    errors += mount_points_query_failure_unittest_run();
    errors += mount_points_excluded_carry_unittest_run();
    errors += mount_points_unittest_run();
    errors += physical_disk_wmi_unittest_run();
    errors += storage_worker_pool_unittest_run();

    if (errors)
        fprintf(stderr, "perflib storage unittest: %d ERROR(S)\n", errors);
    else
        fprintf(stderr, "perflib storage unittest: OK\n");

    return errors;
}

static bool physical_disk_owns_wmi_label(const char *name, RRDLABEL_SRC source __maybe_unused, void *data __maybe_unused)
{
    return strcmp(name, "model") == 0 || strcmp(name, "device_id") == 0;
}

// Sets model and device_id on the chart to exactly the disk's current values: a chart ID revived for a new disk
// still carries the previous disk's labels. A label changed after a chart's first rrdset_done() reaches parents and
// alerts only when the chart is marked updated, as GetFSRMQuota.c does.
static void physical_disk_chart_set_wmi_labels(RRDSET *st, struct physical_disk *d)
{
    if (!st)
        return;

    RRDLABELS *labels = rrdlabels_create();
    if (d->model)
        rrdlabels_add(labels, "model", string2str(d->model), RRDLABEL_SRC_AUTO);
    if (d->device_id)
        rrdlabels_add(labels, "device_id", string2str(d->device_id), RRDLABEL_SRC_AUTO);

    bool changed = rrdlabels_replace_subset(st->rrdlabels, labels, physical_disk_owns_wmi_label, NULL);
    rrdlabels_destroy(labels);

    if (!changed)
        return;

    rrdset_flag_set(st, RRDSET_FLAG_METADATA_UPDATE);
    rrdhost_flag_set(st->rrdhost, RRDHOST_FLAG_METADATA_UPDATE);
    rrdset_metadata_updated(st);
    rrdset_flag_set(st, RRDSET_FLAG_PENDING_LABEL_RECHECK);
    rrdhost_flag_set(st->rrdhost, RRDHOST_FLAG_PENDING_HEALTH_INITIALIZATION);
}

static void physical_disk_labels(RRDSET *st, void *data)
{
    struct physical_disk *d = data;

    if (d->device)
        rrdlabels_add(st->rrdlabels, "device", string2str(d->device), RRDLABEL_SRC_AUTO);

    if (d->mount_point)
        rrdlabels_add(st->rrdlabels, "mount_point", string2str(d->mount_point), RRDLABEL_SRC_AUTO);

    physical_disk_chart_set_wmi_labels(st, d);
}

static void physical_disk_set_wmi_labels(struct physical_disk *d)
{
    RRDSET *charts[] = {
        d->disk_io.st_io,
        d->disk_ops.st_ops,
        d->disk_util.st_util,
        d->disk_busy.st_busy,
        d->disk_iotime.st_iotime,
        d->disk_qops.st_qops,
        d->disk_await.st_await,
        d->disk_svctm.st_svctm,
        d->disk_avgsz.st_avgsz,
        d->st_split,
    };

    for (size_t i = 0; i < _countof(charts); i++)
        physical_disk_chart_set_wmi_labels(charts[i], d);
}

static void physical_disk_wmi_found(struct physical_disk *d, const DiskDriveInfoWMI *info)
{
    string_freez(d->model);
    d->model = string_strdupz(info->Model);
    string_freez(d->device_id);
    d->device_id = string_strdupz(info->DeviceID);
    d->wmi_pending = false;

    // Charts created before the metadata arrived get the labels now.
    if (d->charts_ready)
        physical_disk_set_wmi_labels(d);

    d->charts_ready = true;
}

static void physical_disk_wmi_update(struct physical_disk *d, int device_index, usec_t now_ut)
{
    DiskDriveInfoWMI info;

    if (!d->wmi_seq) {
        // While waiting to retry, use a newer result that another disk asked for, without asking for one. A disk
        // that has not had a probe of its own yet must not use a result from before it appeared.
        if (d->wmi_checked_seq &&
            disk_wmi_lookup(d->wmi_checked_seq + 1, device_index, &info, &d->wmi_checked_seq) == DISK_WMI_FOUND) {
            physical_disk_wmi_found(d, &info);
            return;
        }

        if (now_ut < d->wmi_retry_after_ut)
            return;

        // A probe posted after this disk's last result covers the disk; any other probe may have run before the disk
        // appeared, so wait for the next one.
        d->wmi_seq = (d->wmi_checked_seq && disk_wmi_posted_seq > d->wmi_checked_seq) ?
            disk_wmi_posted_seq : disk_wmi_posted_seq + 1;
        if (disk_wmi_wanted_seq < d->wmi_seq)
            disk_wmi_wanted_seq = d->wmi_seq;
    }

    switch (disk_wmi_lookup(d->wmi_seq, device_index, &info, &d->wmi_checked_seq)) {
        case DISK_WMI_PENDING:
            if (now_ut - d->first_seen_ut >= DISK_WMI_WAIT_UT)
                d->charts_ready = true;
            break;

        case DISK_WMI_MISSING:
            d->wmi_seq = 0;
            d->wmi_retry_every_ut = d->wmi_retry_every_ut ?
                MIN(d->wmi_retry_every_ut * 2, DISK_WMI_RETRY_MAX_UT) : DISK_WMI_RETRY_MIN_UT;
            d->wmi_retry_after_ut = now_ut + d->wmi_retry_every_ut;
            d->charts_ready = true;
            break;

        case DISK_WMI_FOUND:
            physical_disk_wmi_found(d, &info);
            break;
    }
}

// Drives the metadata state of physical disks against hand-made probe results; no worker thread, no charts.
static int physical_disk_wmi_unittest_run(void)
{
    int errors = 0;
    usec_t t = 1000 * USEC_PER_SEC;

    disk_wmi_init();

    struct physical_disk d0 = { .wmi_pending = true, .first_seen_ut = t };
    physical_disk_wmi_update(&d0, 0, t);
    errors += mount_points_unittest_expect("a new disk asks for a probe", d0.wmi_seq == 1 && disk_wmi_wanted_seq == 1);
    errors += mount_points_unittest_expect("a new disk's charts wait for its metadata", !d0.charts_ready);

    // probe 1 is posted; a disk that appears while it runs must wait for probe 2
    disk_wmi_posted_seq = 1;
    disk_wmi.requested_seq = 1;
    struct physical_disk d1 = { .wmi_pending = true, .first_seen_ut = t };
    physical_disk_wmi_update(&d1, 1, t);
    errors += mount_points_unittest_expect("a disk seen during a probe waits for the next one",
                                           d1.wmi_seq == 2 && disk_wmi_wanted_seq == 2);

    disk_wmi.rows[0] = (DiskDriveInfoWMI){ .Index = 0, .Model = "model-0", .DeviceID = "id-0" };
    disk_wmi.rows[1] = (DiskDriveInfoWMI){ .Index = 1, .Model = "model-1", .DeviceID = "id-1" };
    disk_wmi.count = 2;
    disk_wmi.completed_seq = 1;

    physical_disk_wmi_update(&d0, 0, t + USEC_PER_SEC);
    errors += mount_points_unittest_expect("a probe result labels the disk",
                                           !d0.wmi_pending && d0.charts_ready &&
                                           strcmp(string2str(d0.model), "model-0") == 0 &&
                                           strcmp(string2str(d0.device_id), "id-0") == 0);

    physical_disk_wmi_update(&d1, 1, t + USEC_PER_SEC);
    errors += mount_points_unittest_expect("an earlier probe does not label a later disk",
                                           d1.wmi_pending && !d1.model && !d1.charts_ready);

    physical_disk_wmi_update(&d1, 1, t + DISK_WMI_WAIT_UT);
    errors += mount_points_unittest_expect("the charts stop waiting after the wait limit",
                                           d1.charts_ready && d1.wmi_pending);

    // probe 2 completes without disk 1
    disk_wmi_posted_seq = 2;
    disk_wmi.requested_seq = 2;
    disk_wmi.count = 1;
    disk_wmi.completed_seq = 2;
    usec_t t2 = t + 2 * DISK_WMI_WAIT_UT;
    physical_disk_wmi_update(&d1, 1, t2);
    errors += mount_points_unittest_expect("a disk missing from a probe is retried later",
                                           d1.wmi_pending && d1.wmi_seq == 0 &&
                                           d1.wmi_retry_after_ut == t2 + DISK_WMI_RETRY_MIN_UT);

    physical_disk_wmi_update(&d1, 1, t2 + USEC_PER_SEC);
    errors += mount_points_unittest_expect("no retry before the retry time", d1.wmi_seq == 0);

    physical_disk_wmi_update(&d1, 1, t2 + DISK_WMI_RETRY_MIN_UT);
    errors += mount_points_unittest_expect("the retry asks for a new probe", d1.wmi_seq == 3);

    // probe 3 returns the disk with neither value
    disk_wmi.rows[0] = (DiskDriveInfoWMI){ .Index = 1 };
    disk_wmi.count = 1;
    disk_wmi.completed_seq = 3;
    usec_t t3 = t2 + DISK_WMI_RETRY_MIN_UT + USEC_PER_SEC;
    physical_disk_wmi_update(&d1, 1, t3);
    errors += mount_points_unittest_expect("a row without model and device id is a miss",
                                           d1.wmi_pending && d1.wmi_seq == 0 && !d1.model);
    errors += mount_points_unittest_expect("the second miss waits twice as long",
                                           d1.wmi_retry_after_ut == t3 + 2 * DISK_WMI_RETRY_MIN_UT);

    // keep missing: the wait stops growing at the maximum
    for (int i = 0; i < 16; i++) {
        usec_t now = d1.wmi_retry_after_ut;
        physical_disk_wmi_update(&d1, 1, now);
        disk_wmi_posted_seq = d1.wmi_seq;
        disk_wmi.requested_seq = d1.wmi_seq;
        disk_wmi.completed_seq = d1.wmi_seq;
        physical_disk_wmi_update(&d1, 1, now + USEC_PER_SEC);
    }
    errors += mount_points_unittest_expect("the retry wait is capped", d1.wmi_retry_every_ut == DISK_WMI_RETRY_MAX_UT);

    // while waiting to retry, an unchanged result is not used again and asks for no probe
    usec_t waiting = d1.wmi_retry_after_ut - USEC_PER_SEC;
    uint64_t wanted = disk_wmi_wanted_seq;
    physical_disk_wmi_update(&d1, 1, waiting);
    errors += mount_points_unittest_expect("a waiting disk asks for no probe",
                                           d1.wmi_pending && d1.wmi_seq == 0 && disk_wmi_wanted_seq == wanted);

    // at its retry time, a probe already posted after the disk's last result serves it
    struct physical_disk d3 = d1;
    disk_wmi_posted_seq = disk_wmi.completed_seq + 1;
    disk_wmi.requested_seq = disk_wmi_posted_seq;
    physical_disk_wmi_update(&d3, 1, d3.wmi_retry_after_ut);
    errors += mount_points_unittest_expect("a retry uses a probe already in flight", d3.wmi_seq == disk_wmi_posted_seq);
    disk_wmi_posted_seq = disk_wmi.completed_seq;
    disk_wmi.requested_seq = disk_wmi.completed_seq;

    // a newer result, asked for by another disk, labels the waiting disk before its retry time
    disk_wmi.rows[0] = (DiskDriveInfoWMI){ .Index = 1, .Model = "model-1b", .DeviceID = "id-1b" };
    disk_wmi.completed_seq++;
    disk_wmi.requested_seq = disk_wmi.completed_seq;
    disk_wmi_posted_seq = disk_wmi.completed_seq;
    physical_disk_wmi_update(&d1, 1, waiting);
    errors += mount_points_unittest_expect("a waiting disk uses a newer result",
                                           !d1.wmi_pending && strcmp(string2str(d1.model), "model-1b") == 0);

    // a disk that replaces another with the same index ignores the result from before it appeared
    struct physical_disk d2 = { .wmi_pending = true, .first_seen_ut = waiting };
    physical_disk_wmi_update(&d2, 1, waiting);
    errors += mount_points_unittest_expect("a new disk ignores a result from before it appeared",
                                           d2.wmi_pending && !d2.model && d2.wmi_seq == disk_wmi_posted_seq + 1);

    string_freez(d0.model);
    string_freez(d0.device_id);
    string_freez(d1.model);
    string_freez(d1.device_id);
    disk_wmi_stop();

    return errors;
}

static bool str_is_numeric(const char *s)
{
    while (*s)
        if (!isdigit((uint8_t)*s++))
            return false;
    return true;
}

static inline uint64_t perflib_idle_time_percent(COUNTER_DATA *d)
{
    if (!d->updated)
        return 0.0;

    ULONGLONG data1 = d->current.Data;
    ULONGLONG data0 = d->previous.Data;
    LONGLONG time1 = d->current.Time;
    LONGLONG time0 = d->previous.Time;

    if (data1 >= data0 && time1 > time0 && time0) {
        uint64_t pcent = 100 * (data1 - data0) / (time1 - time0);
        return pcent > 100 ? 100 : pcent;
    }

    return 0;
}

static bool do_physical_disk(PERF_DATA_BLOCK *pDataBlock, int update_every, usec_t now_ut)
{
    DICTIONARY *dict = physicalDisks;

    disk_wmi_begin_pass();

    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "PhysicalDisk");
    if (!pObjectType)
        return false;

    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi)
            break;

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer)))
            strncpyz(windows_shared_buffer, "[unknown]", sizeof(windows_shared_buffer) - 1);

        int device_index = -1;
        char *device = windows_shared_buffer;
        char mount_point[128];
        mount_point[0] = '\0';

        struct physical_disk *d;
        bool is_system;
        if (strcasecmp(windows_shared_buffer, "_Total") == 0) {
            d = &system_physical_total;
            is_system = true;
        } else {
            char *space;
            if ((space = strchr(windows_shared_buffer, ' '))) {
                *space++ = '\0';
                strncpyz(mount_point, space, sizeof(mount_point) - 1);
            }

            if (str_is_numeric(windows_shared_buffer)) {
                device_index = str2ull(device, NULL);
                snprintfz(windows_shared_buffer, sizeof(windows_shared_buffer), "Disk %d", device_index);
                device = windows_shared_buffer;
            }

            d = dictionary_set(dict, device, NULL, sizeof(*d));
            is_system = false;
        }
        d->last_collected = now_ut;

        if (!d->collected_metadata) {
            d->device = string_strdupz(device);
            d->mount_point = string_strdupz(mount_point);
            d->collected_metadata = true;

            // Only disks named by their number can be matched to a Win32_DiskDrive row.
            d->wmi_pending = !is_system && device_index != -1;
            d->charts_ready = !d->wmi_pending;
            d->first_seen_ut = now_ut;
        }

        if (d->wmi_pending)
            physical_disk_wmi_update(d, device_index, now_ut);

        // A new disk's charts wait briefly for its metadata, so that they start with their labels.
        if (!is_system && !d->charts_ready)
            continue;

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->diskReadBytesPerSec) &&
            perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->diskWriteBytesPerSec)) {
            if (is_system)
                common_system_io(
                    d->diskReadBytesPerSec.current.Data, d->diskWriteBytesPerSec.current.Data, update_every);
            else
                common_disk_io(
                    &d->disk_io,
                    device,
                    NULL,
                    d->diskReadBytesPerSec.current.Data,
                    d->diskWriteBytesPerSec.current.Data,
                    update_every,
                    physical_disk_labels,
                    d);
        }

        if (is_system)
            continue;

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->diskReadsPerSec) &&
            perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->diskWritesPerSec)) {
            common_disk_ops(
                &d->disk_ops,
                device,
                NULL,
                d->diskReadsPerSec.current.Data,
                d->diskWritesPerSec.current.Data,
                update_every,
                physical_disk_labels,
                d);
        }

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->percentIdleTime)) {
            common_disk_util(
                &d->disk_util,
                device,
                NULL,
                100 - perflib_idle_time_percent(&d->percentIdleTime),
                update_every,
                physical_disk_labels,
                d);
        }

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->percentDiskTime)) {
            common_disk_busy(
                &d->disk_busy,
                device,
                NULL,
                d->percentDiskTime.current.Data / NS100_PER_MS,
                update_every,
                physical_disk_labels,
                d);
        }

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->percentDiskReadTime) &&
            perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->percentDiskWriteTime)) {
            common_disk_iotime(
                &d->disk_iotime,
                device,
                NULL,
                d->percentDiskReadTime.current.Data / NS100_PER_MS,
                d->percentDiskWriteTime.current.Data / NS100_PER_MS,
                update_every,
                physical_disk_labels,
                d);
        }

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->currentDiskQueueLength)) {
            common_disk_qops(
                &d->disk_qops,
                device,
                NULL,
                d->currentDiskQueueLength.current.Data,
                update_every,
                physical_disk_labels,
                d);
        }

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->averageDiskSecondsPerRead) &&
            perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->averageDiskSecondsPerWrite)) {
            // Samples that cannot form an interval keep the previous behavior of reporting 0.
            double read_ms, write_ms;
            perflib_average_timer_ms(&d->averageDiskSecondsPerRead, &read_ms);
            perflib_average_timer_ms(&d->averageDiskSecondsPerWrite, &write_ms);
            common_disk_await(
                &d->disk_await,
                device,
                NULL,
                read_ms,
                write_ms,
                update_every,
                physical_disk_labels,
                d);
        }

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->averageDiskSecondsPerTransfer)) {
            double transfer_ms;
            perflib_average_timer_ms(&d->averageDiskSecondsPerTransfer, &transfer_ms);
            common_disk_svctm(
                &d->disk_svctm,
                device,
                NULL,
                transfer_ms,
                update_every,
                physical_disk_labels,
                d);
        }

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->averageDiskBytesPerRead) &&
            perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->averageDiskBytesPerWrite)) {
            uint64_t read_bytes, write_bytes;
            perflib_average_bulk_integer(&d->averageDiskBytesPerRead, &read_bytes);
            perflib_average_bulk_integer(&d->averageDiskBytesPerWrite, &write_bytes);
            common_disk_avgsz(
                &d->disk_avgsz,
                device,
                NULL,
                read_bytes,
                write_bytes,
                update_every,
                physical_disk_labels,
                d);
        }

        if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &d->splitIoPerSec)) {
            if (!d->st_split) {
                d->st_split = rrdset_create_localhost(
                    "disk_split",
                    device,
                    NULL,
                    "iops",
                    "disk.split",
                    "Split I/O Operations",
                    "operations/s",
                    _COMMON_PLUGIN_NAME,
                    _COMMON_PLUGIN_MODULE_NAME,
                    NETDATA_CHART_PRIO_DISK_SPLIT,
                    update_every,
                    RRDSET_TYPE_LINE);

                d->rd_split = rrddim_add(d->st_split, "discards", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);

                physical_disk_labels(d->st_split, d);
            }

            rrddim_set_by_pointer(d->st_split, d->rd_split, d->splitIoPerSec.current.Data);
            rrdset_done(d->st_split);
        }
    }

    disk_wmi_post(now_ut);

    // cleanup - delete callback will handle resource cleanup
    perflib_dictionary_remove_stale(dict, offsetof(struct physical_disk, last_collected), now_ut, false);

    return true;
}

int do_PerflibStorage(int update_every, usec_t dt __maybe_unused)
{
    DWORD logical_id, physical_id;

    if (unlikely(!storage_initialized)) {
        initialize();
    }

    logical_id = RegistryFindIDByName("LogicalDisk");
    physical_id = RegistryFindIDByName("PhysicalDisk");

    // Each perflibGetPerformanceData() call reuses the same internal buffer, so we must
    // query and consume each block before issuing the next call to avoid pointer aliasing.
    usec_t now_ut = now_monotonic_usec();

    // must happen before the perflib pass: it resolves perflib device names to mount paths
    mount_points_refresh(now_ut);

    volume_space_cancel_expired();
    volume_space_cycle_results = volume_space_collect_results();
    volume_space_extra_targets = dictionary_create(DICT_OPTION_SINGLE_THREADED);

    // A missing registry object is a transient collection failure; returning success keeps this
    // module enabled while the next cycle retries the query.
    bool logical_collected = false;
    if (logical_id != PERFLIB_REGISTRY_NAME_NOT_FOUND) {
        PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(logical_id);
        if (pDataBlock)
            logical_collected = do_logical_disk(pDataBlock, update_every, now_ut);
    }

    volume_space_submit(volume_space_extra_targets, now_ut);
    do_mount_points(volume_space_cycle_results, update_every, now_ut);
    dictionary_destroy(volume_space_cycle_results);
    volume_space_cycle_results = NULL;
    dictionary_destroy(volume_space_extra_targets);
    volume_space_extra_targets = NULL;
    // Discovery, not the slow query batch, determines whether an instance disappeared. A blocked
    // volume query must not prevent cleanup of a path removed from the current mount snapshot.
    if (mountPointsEvictionSafe)
        logical_disk_evict_stale(now_ut, logical_collected);

    if (physical_id != PERFLIB_REGISTRY_NAME_NOT_FOUND) {
        PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(physical_id);
        if (pDataBlock)
            do_physical_disk(pDataBlock, update_every, now_ut);
    }

    return 0;
}

void do_PerflibStorage_cleanup(void)
{
    if (!storage_initialized)
        return;

    netdata_mutex_lock(&volume_space_mutex);
    volume_space_worker_stop = true;
    mount_points_worker_stop = true;
    netdata_cond_broadcast(&volume_space_cond);
    netdata_mutex_unlock(&volume_space_mutex);

    storage_worker_pool_signal_cancel(&volume_space_pool);
    storage_worker_pool_signal_cancel(&mount_points_pool);

    // With the other workers already cancelling their I/O, stop the disk metadata worker. It uses only its own
    // state, which disk_wmi_stop() keeps when the worker does not exit, so the rest of the cleanup does not depend on it.
    disk_wmi_stop();

    if (!storage_worker_pool_join(&volume_space_pool))
        return;

    if (!storage_worker_pool_join(&mount_points_pool))
        return;

    netdata_mutex_lock(&volume_space_mutex);
    dictionary_destroy(volume_space_request);
    volume_space_request = NULL;
    dictionary_destroy(volume_space_results);
    volume_space_results = NULL;
    dictionary_destroy(volume_space_inflight);
    volume_space_inflight = NULL;
    dictionary_destroy(volume_space_latest_generation);
    volume_space_latest_generation = NULL;
    for (size_t i = 0; i < MOUNT_POINTS_WORKER_SLOT_COUNT; i++) {
        mount_points_snapshot_destroy(mount_points_worker_results[i]);
        mount_points_worker_results[i] = NULL;
    }
    netdata_mutex_unlock(&volume_space_mutex);

    volume_space_mutex_initialized = false;
    netdata_cond_destroy(&volume_space_cond);
    netdata_mutex_destroy(&volume_space_mutex);

    dictionary_destroy(logicalDisks);
    logicalDisks = NULL;
    dictionary_destroy(physicalDisks);
    physicalDisks = NULL;
    dictionary_destroy(mountPoints);
    mountPoints = NULL;
    dictionary_destroy(deviceMountPaths);
    deviceMountPaths = NULL;
    dictionary_destroy(mountPointVolumeIds);
    mountPointVolumeIds = NULL;
    dictionary_destroy(uncertainMountPoints);
    uncertainMountPoints = NULL;
    dictionary_destroy(excludedDeviceNames);
    excludedDeviceNames = NULL;
    simple_pattern_free(excluded_logical_disk_paths);
    excluded_logical_disk_paths = NULL;
    storage_initialized = false;
    mountPointsEvictionSafe = false;
    mountPointsPrimed = false;
    deviceMappingIncomplete = false;
    volume_space_last_cancel_log_ut = 0;
    volume_space_last_timeout_log_ut = 0;
    volume_space_pool_warning_active = false;
    mountPointsDiscoveryWarningActive = false;
}
