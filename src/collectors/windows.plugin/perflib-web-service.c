// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

// A typed dimension (see PERFLIB_DIM_TYPED) whose elapsed-time counter is read against the wall clock.
#define PERFLIB_DIM_TYPED_WALL(counter_key, dim_id, dim_multiplier, dim_divisor)                                     \
    {.cd = {.key = (counter_key), .elapsed_time_uses_wall_clock = true},                                              \
     .id = (dim_id),                                                                                                   \
     .multiplier = (dim_multiplier),                                                                                   \
     .divisor = (dim_divisor),                                                                                         \
     .typed = true}

struct web_service {
    // the counters of the requests_by_type_rate row, read once per collection for both request charts
    COUNTER_DATA methods[PERFLIB_CHART_MAX_DIMS];
    struct perflib_instance_charts charts;
};

struct iis_app {
    bool seen;
    struct perflib_instance_charts charts;
};

// One chart per counter: w3wp_charts[i] charts counters[i], the app's aggregate over its worker processes.
#define W3SVC_W3WP_COUNTERS 13

struct ws3svc_w3wp_data {
    bool seen;
    DICTIONARY *workers;
    COUNTER_DATA counters[W3SVC_W3WP_COUNTERS];
    struct perflib_instance_charts charts;
};

// Sum of the requests_by_type_rate counters, all of them read this collection.
static bool website_requests_rate(
    const struct perflib_chart *chart,
    const struct perflib_instance *inst,
    COUNTER_DATA *counters,
    collected_number *values);

static bool app_pool_state(
    const struct perflib_chart *chart,
    const struct perflib_instance *inst __maybe_unused,
    COUNTER_DATA *counters,
    collected_number *values)
{
    // one dimension per state, 1..7; the first one reads the counter
    uint32_t current_state = (uint32_t)counters[0].current.Data;
    for (size_t d = 0; d < chart->dim_count; d++)
        values[d] = (current_state == d + 1) ? 1 : 0;
    return true;
}

// The uptime charts are not updated while their counter reads 0.
static bool app_pool_nonzero(
    const struct perflib_chart *chart __maybe_unused,
    const struct perflib_instance *inst __maybe_unused,
    COUNTER_DATA *counters,
    collected_number *values __maybe_unused)
{
    return counters[0].current.Data != 0;
}

static bool app_pool_total_uptime(
    const struct perflib_chart *chart __maybe_unused,
    const struct perflib_instance *inst __maybe_unused,
    COUNTER_DATA *counters,
    collected_number *values __maybe_unused)
{
    return counters[0].current.Frequency != 0 && counters[0].current.Data != 0;
}

static const struct perflib_chart website_charts[] = {
    {.id = "traffic",
     .family = "traffic",
     .context = "iis.website_traffic",
     .title = "Website traffic",
     .units = "bytes/s",
     .priority = PRIO_WEBSITE_IIS_TRAFFIC,
     .chart_type = RRDSET_TYPE_AREA,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Bytes Received", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Total Bytes Sent", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "ftp_file_transfer_rate",
     .family = "traffic",
     .context = "iis.website_ftp_file_transfer_rate",
     .title = "Website FTP file transfer rate",
     .units = "files/s",
     .priority = PRIO_WEBSITE_IIS_FTP_FILE_TRANSFER_RATE,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Files Received", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Total Files Sent", "sent", -1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "active_connections_count",
     .family = "connections",
     .context = "iis.website_active_connections_count",
     .title = "Website active connections",
     .units = "connections",
     .priority = PRIO_WEBSITE_IIS_ACTIVE_CONNECTIONS_COUNT,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Current Connections", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "connection_attempts_rate",
     .family = "connections",
     .context = "iis.website_connection_attempts_rate",
     .title = "Website connections attempts",
     .units = "attempts/s",
     .priority = PRIO_WEBSITE_IIS_CONNECTIONS_ATTEMPT,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Connection Attempts (all instances)", "connection", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "users_count",
     .family = "requests",
     .context = "iis.website_users_count",
     .title = "Website users with pending requests",
     .units = "users",
     .priority = PRIO_WEBSITE_IIS_USERS,
     .chart_type = RRDSET_TYPE_STACKED,
     PERFLIB_DIMS(
         PERFLIB_DIM("Current Anonymous Users", "anonymous", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM("Current NonAnonymous Users", "non_anonymous", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "isapi_extension_requests_count",
     .family = "requests",
     .context = "iis.website_isapi_extension_requests_count",
     .title = "ISAPI extension requests",
     .units = "requests",
     .priority = PRIO_WEBSITE_IIS_ISAPI_EXT_REQUEST_COUNT,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Current ISAPI Extension Requests", "isapi", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "isapi_extension_requests_rate",
     .family = "requests",
     .context = "iis.website_isapi_extension_requests_rate",
     .title = "Website extensions request",
     .units = "requests/s",
     .priority = PRIO_WEBSITE_IIS_ISAPI_EXT_REQUEST_RATE,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total ISAPI Extension Requests", "isapi", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "errors_rate",
     .family = "requests",
     .context = "iis.website_errors_rate",
     .title = "Website errors",
     .units = "errors/s",
     .priority = PRIO_WEBSITE_IIS_ERRORS_RATE,
     .chart_type = RRDSET_TYPE_STACKED,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Locked Errors", "document_locked", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Total Not Found Errors", "document_not_found", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "logon_attempts_rate",
     .family = "logon",
     .context = "iis.website_logon_attempts_rate",
     .title = "Website logon attempts",
     .units = "attempts/s",
     .priority = PRIO_WEBSITE_IIS_LOGON_ATTEMPTS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Logon Attempts", "logon", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "uptime",
     .family = "uptime",
     .context = "iis.website_uptime",
     .title = "Website uptime",
     .units = "seconds",
     .priority = PRIO_WEBSITE_IIS_UPTIME,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Service Uptime", "uptime", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "requests_rate",
     .family = "requests",
     .context = "iis.website_requests_rate",
     .title = "Website requests rate",
     .units = "requests/s",
     .priority = PRIO_WEBSITE_IIS_REQUESTS_RATE,
     .chart_type = RRDSET_TYPE_LINE,
     .instance_values = website_requests_rate,
     PERFLIB_DIMS(
         PERFLIB_DIM(NULL, "requests", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "requests_by_type_rate",
     .family = "requests",
     .context = "iis.website_requests_by_type_rate",
     .title = "Website requests rate",
     .units = "requests/s",
     .priority = PRIO_WEBSITE_IIS_REQUESTS_BY_TYPE_RATE,
     .chart_type = RRDSET_TYPE_STACKED,
     PERFLIB_DIMS(
         PERFLIB_DIM("Options Requests/sec", "options", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Get Requests/sec", "get", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Post Requests/sec", "post", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Head Requests/sec", "head", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Put Requests/sec", "put", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Delete Requests/sec", "delete", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Trace Requests/sec", "trace", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Move Requests/sec", "move", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Copy Requests/sec", "copy", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Mkcol Requests/sec", "mkcol", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Propfind Requests/sec", "propfind", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Proppatch Requests/sec", "proppatch", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Search Requests/sec", "search", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Lock Requests/sec", "lock", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Unlock Requests/sec", "unlock", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Other Request Methods/sec", "other", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
};

#define WEBSITE_REQUESTS_BY_TYPE_ROW 11
#define WEBSITE_REQUEST_METHODS (website_charts[WEBSITE_REQUESTS_BY_TYPE_ROW].dim_count)

static bool website_requests_rate(
    const struct perflib_chart *chart __maybe_unused,
    const struct perflib_instance *inst,
    COUNTER_DATA *counters __maybe_unused,
    collected_number *values)
{
    struct web_service *p = inst->data;
    uint64_t requests = 0;
    for (size_t i = 0; i < WEBSITE_REQUEST_METHODS; i++) {
        if (!p->methods[i].updated)
            return false;
        requests += p->methods[i].current.Data;
    }
    values[0] = (collected_number)requests;
    return true;
}

_Static_assert(_countof(website_charts) == 12, "website_charts rows");

enum app_pool_row {
    APP_POOL_CURRENT_UPTIME_ROW = 8,
    APP_POOL_TIME_SINCE_FAILURE_ROW = 9,
};

static const struct perflib_chart app_pool_charts[] = {
    {.id = "current_state",
     .family = "app pool status",
     .context = "iis.application_pool_current_status",
     .title = "IIS App Pool current status",
     .units = "status",
     .priority = PRIO_IIS_APP_POOL_STATE,
     .chart_type = RRDSET_TYPE_LINE,
     .instance_values = app_pool_state,
     PERFLIB_DIMS(
         PERFLIB_DIM("Current Application Pool State", "uninitialized", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM(NULL, "initialized", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM(NULL, "running", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM(NULL, "disabling", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM(NULL, "disabled", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM(NULL, "shutdown_pending", 1, 1, RRD_ALGORITHM_ABSOLUTE),
         PERFLIB_DIM(NULL, "delete_pending", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "current_worker_processes",
     .family = "app pool worker processes",
     .context = "iis.application_pool_current_worker_processes",
     .title = "IIS App Pool worker processes currently running",
     .units = "processes",
     .priority = PRIO_IIS_APP_POOL_WORKER_PROCESSES_CURRENT,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Current Worker Processes", "running", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "maximum_worker_processes",
     .family = "app pool worker processes",
     .context = "iis.application_pool_maximum_worker_processes",
     .title = "IIS App Pool maximum created worker processes",
     .units = "processes",
     .priority = PRIO_IIS_APP_POOL_WORKER_PROCESSES_MAX,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Maximum Worker Processes", "created", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "worker_processes_created",
     .family = "app pool worker processes",
     .context = "iis.application_pool_worker_processes_created",
     .title = "IIS App Pool worker processes created",
     .units = "processes/s",
     .priority = PRIO_IIS_APP_POOL_TOTAL_WORKER_PROCESSES_CREATED,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Worker Processes Created", "created", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "recent_worker_process_failures",
     .family = "app pool failures",
     .context = "iis.application_pool_recent_worker_process_failures",
     .title = "IIS App Pool worker process failures during the rapid-fail protection interval",
     .units = "failures/s",
     .priority = PRIO_IIS_APP_POOL_WORKER_PROCESS_RECENT_FAILURES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Recent Worker Process Failures", "failures", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "worker_process_failures",
     .family = "app pool failures",
     .context = "iis.application_pool_worker_process_failures",
     .title = "IIS App Pool worker process failures",
     .units = "failures/s",
     .priority = PRIO_IIS_APP_POOL_TOTAL_WORKER_PROCESS_FAILURES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Worker Process Failures", "crash", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Total Worker Process Ping Failures", "ping", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Total Worker Process Startup Failures", "startup", 1, 1, RRD_ALGORITHM_INCREMENTAL),
         PERFLIB_DIM("Total Worker Process Shutdown Failures", "shutdown", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "recycles",
     .family = "app pool recycles",
     .context = "iis.application_pool_recycles",
     .title = "IIS App Pool recycles",
     .units = "recycles/s",
     .priority = PRIO_IIS_APP_POOL_RECYCLES,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Application Pool Recycles", "recycles", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "uptime",
     .family = "app pool uptime",
     .context = "iis.application_pool_uptime",
     .title = "IIS App Pool uptime",
     .units = "seconds",
     .priority = PRIO_IIS_APP_POOL_TOTAL_UPTIME,
     .chart_type = RRDSET_TYPE_LINE,
     .instance_values = app_pool_total_uptime,
     PERFLIB_DIMS(
         PERFLIB_DIM_TYPED_WALL("Total Application Pool Uptime", "uptime", 1, 1))},
    {.id = "current_uptime",
     .family = "app pool uptime",
     .context = "iis.application_pool_current_uptime",
     .title = "IIS App Pool current uptime",
     .units = "seconds",
     .priority = PRIO_IIS_APP_POOL_CURRENT_UPTIME,
     .chart_type = RRDSET_TYPE_LINE,
     .instance_values = app_pool_nonzero,
     PERFLIB_DIMS(
         PERFLIB_DIM_TYPED_WALL("Current Application Pool Uptime", "uptime", 1, 1))},
    {.id = "time_since_failure",
     .family = "app pool worker process",
     .context = "iis.application_pool_time_since_last_worker_process_failure",
     .title = "Time since the last IIS worker process failure",
     .units = "seconds",
     .priority = PRIO_IIS_APP_POOL_TIME_SINCE_FAILURE,
     .chart_type = RRDSET_TYPE_LINE,
     .instance_values = app_pool_nonzero,
     PERFLIB_DIMS(
         PERFLIB_DIM_TYPED_WALL("Time Since Last Worker Process Failure", "seconds", 1, 1))},
};

_Static_assert(_countof(app_pool_charts) == 10, "app_pool_charts rows");

static const struct perflib_chart w3wp_charts[] = {
    {.id = "active_threads",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_active_threads",
     .title = "Threads actively processing requests in the worker process",
     .units = "threads",
     .priority = PRIO_W3SVC_W3WP_ACTIVE_THREADS,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Active Threads Count", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "requests_total",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_requests_total",
     .title = "HTTP requests served by the worker process.",
     .units = "requests/s",
     .priority = PRIO_W3SVC_W3WP_REQUESTS_TOTAL,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total HTTP Requests Served", "requests", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "requests_active",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_requests_active",
     .title = "Current number of requests being processed by the worker process",
     .units = "requests",
     .priority = PRIO_W3SVC_W3WP_REQUESTS_ACTIVE,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Active Requests", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "file_cache_mem_usage",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_file_cache_mem_usage",
     .title = "Current memory usage by the worker process.",
     .units = "bytes",
     .priority = PRIO_W3SVC_W3WP_FILE_CACHE_MEM_USAGE,
     .chart_type = RRDSET_TYPE_AREA,
     PERFLIB_DIMS(
         PERFLIB_DIM("Current File Cache Memory Usage", "used", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "files_cache_total",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_files_cache_total",
     .title = "Files whose contents were ever added to the cache",
     .units = "files/s",
     .priority = PRIO_W3SVC_W3WP_FILE_CACHE_TOTAL,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Files Cached", "cached_files", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "files_flushed_total",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_files_flushed_total",
     .title = "File handles that have been removed from the cache",
     .units = "flushes/s",
     .priority = PRIO_W3SVC_W3WP_FILE_FLUSHED_TOTAL,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Flushed Files", "file_handles", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "uri_cache_flushed",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_uri_cache_flushed",
     .title = "URI cache flushes",
     .units = "flushes/s",
     .priority = PRIO_W3SVC_W3WP_URI_FLUSHED_TOTAL,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Flushed URIs", "cached_uris", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "total_uri_cached",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_total_uri_cached",
     .title = "URI information blocks added to the cache",
     .units = "blocks/s",
     .priority = PRIO_W3SVC_W3WP_URI_CACHED_TOTAL,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total URIs Cached", "uri_cache_blocks", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "total_metadata_cache",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_total_metadata_cached",
     .title = "Metadata information blocks added to the user-mode cache",
     .units = "blocks/s",
     .priority = PRIO_W3SVC_W3WP_METADATA_CACHED,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Metadata Cached", "metadata_blocks", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "total_metadata_flushed",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_total_metadata_flushed",
     .title = "User-mode metadata cache flushed",
     .units = "flushes/s",
     .priority = PRIO_W3SVC_W3WP_METADATA_FLUSHED,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Total Flushed Metadata", "metadata_blocks", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
    {.id = "output_cache_active_flushed_items",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_output_cache_active_flushed_items",
     .title = "Items flushed but still in memory for active responses",
     .units = "items",
     .priority = PRIO_W3SVC_W3WP_OUTPUT_CACHE_ACTIVE_FLUSH,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Output Cache Current Flushed Items", "used", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "output_cache_memory_usage",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_output_cache_memory_usage",
     .title = "Current number of bytes used by output cache",
     .units = "bytes",
     .priority = PRIO_W3SVC_W3WP_OUTPUT_CACHE_MEMORY_USAGE,
     .chart_type = RRDSET_TYPE_AREA,
     PERFLIB_DIMS(
         PERFLIB_DIM("Output Cache Current Memory Usage", "used", 1, 1, RRD_ALGORITHM_ABSOLUTE))},
    {.id = "output_cache_flushed_total",
     .family = "w3svc w3wp",
     .context = "iis.w3svc_w3wp_output_cache_flushed_total",
     .title = "Flushes of output cache",
     .units = "flushes/s",
     .priority = PRIO_W3SVC_W3WP_OUTPUT_CACHE_FLUSHED_TOTAL,
     .chart_type = RRDSET_TYPE_LINE,
     PERFLIB_DIMS(
         PERFLIB_DIM("Output Cache Total Flushes", "output_cache_entries", 1, 1, RRD_ALGORITHM_INCREMENTAL))},
};

_Static_assert(_countof(w3wp_charts) == W3SVC_W3WP_COUNTERS, "one w3wp chart per aggregated counter");

// Serves the per-method counters from the site's read of this collection; reads the rest from the instance.
static bool website_read(const struct perflib_instance *inst, COUNTER_DATA *cd)
{
    struct web_service *p = inst->data;
    for (size_t i = 0; i < WEBSITE_REQUEST_METHODS; i++) {
        if (p->methods[i].key != cd->key)
            continue;
        if (!p->methods[i].updated)
            return false;
        cd->previous = p->methods[i].previous;
        cd->current = p->methods[i].current;
        return true;
    }
    return perflibGetInstanceCounter(inst->pDataBlock, inst->pObjectType, inst->pi, cd);
}

// Serves a w3wp chart's counter from the app's aggregate over its worker processes.
static bool w3wp_read(const struct perflib_instance *inst, COUNTER_DATA *cd)
{
    struct ws3svc_w3wp_data *p = inst->data;
    for (size_t i = 0; i < W3SVC_W3WP_COUNTERS; i++) {
        if (p->counters[i].key != cd->key)
            continue;
        if (!p->counters[i].updated)
            return false;
        cd->previous = p->counters[i].previous;
        cd->current = p->counters[i].current;
        return true;
    }
    return false;
}

static const struct perflib_instance_chart_set website_set = PERFLIB_INSTANCE_CHART_SET(
    website_charts,
    .type = "iis",
    .module = "PerflibWebService",
    .id_prefix = "website_",
    .label_key = "website",
    .read = website_read);
static const struct perflib_instance_chart_set app_pool_set = PERFLIB_INSTANCE_CHART_SET(
    app_pool_charts,
    .type = "iis",
    .module = "PerflibWebService",
    .id_prefix = "application_pool_",
    .label_key = "app_pool");
static const struct perflib_instance_chart_set w3wp_set = PERFLIB_INSTANCE_CHART_SET(
    w3wp_charts,
    .type = "iis",
    .module = "PerflibWebService",
    .id_prefix = "w3svc_w3wp_",
    .label_key = "app",
    .read = w3wp_read);

// Updates every chart of one instance. The ids are formatted, then sanitized as a whole, as they always were; two
// app-pool charts have always formatted theirs with one more byte.
static void iis_instance_charts_update(
    const struct perflib_instance_chart_set *set,
    struct perflib_instance_charts *state,
    const char *name,
    const struct perflib_instance *inst,
    int update_every)
{
    for (size_t i = 0; i < set->count; i++) {
        char id[RRD_ID_LENGTH_MAX + 1];
        size_t id_size = RRD_ID_LENGTH_MAX;
        if (set == &app_pool_set && (i == APP_POOL_CURRENT_UPTIME_ROW || i == APP_POOL_TIME_SINCE_FAILURE_ROW))
            id_size = sizeof(id);
        snprintfz(id, id_size, "%s%s_%s", set->id_prefix, name, set->charts[i].id);
        netdata_fix_chart_name(id);

        bool created;
        RRDSET *st = perflib_instance_chart_update(set, state, i, id, name, inst, update_every, &created);
        if (st)
            rrdset_done(st);
    }
}

static bool w3svc_w3wp_counter_is_incremental(size_t index)
{
    return w3wp_charts[index].dims[0].algorithm == RRD_ALGORITHM_INCREMENTAL;
}

static void dict_web_service_insert_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct web_service *p = value;
    for (size_t i = 0; i < WEBSITE_REQUEST_METHODS; i++)
        p->methods[i].key = website_charts[WEBSITE_REQUESTS_BY_TYPE_ROW].dims[i].cd.key;
}

static void dict_wesvc_w3wp_insert_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct ws3svc_w3wp_data *p = value;
    for (size_t i = 0; i < W3SVC_W3WP_COUNTERS; i++)
        p->counters[i].key = w3wp_charts[i].dims[0].cd.key;
    p->workers = perflib_worker_dictionary_create(W3SVC_W3WP_COUNTERS);
}

static DICTIONARY *web_services = NULL;
static DICTIONARY *app_pools = NULL;
static DICTIONARY *w3svc_w3wp_service = NULL;
static bool app_pool_snapshot_complete = false;

static void dict_app_pool_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct iis_app *p = value;
    perflib_instance_charts_release(&p->charts);
}

static char *iis_worker_numeric_suffix(char *name)
{
    char *suffix = strrchr(name, '#');
    if (!suffix || suffix == name || !suffix[1])
        return NULL;

    for (const char *digit = suffix + 1; *digit; digit++) {
        if (*digit < '0' || *digit > '9')
            return NULL;
    }

    return suffix;
}

const char *iis_worker_app_name(
    const char *name,
    const char *pid,
    DICTIONARY *current_worker_instances,
    char *buffer,
    size_t buffer_size)
{
    if (!name || !buffer || !buffer_size)
        return NULL;

    strncpyz(buffer, name, buffer_size - 1);

    if (!app_pool_snapshot_complete) {
        // An unavailable app-pool snapshot cannot authorize names retained from a previous cycle.
        char *suffix = iis_worker_numeric_suffix(buffer);
        if (!suffix)
            return buffer;

        char worker_name[PERFLIB_MAX_NAME_LENGTH];
        *suffix = '\0';
        snprintfz(worker_name, sizeof(worker_name), "%s_%s", pid ? pid : "", buffer);
        if (pid && current_worker_instances && dictionary_get(current_worker_instances, worker_name))
            return buffer;

        strncpyz(buffer, name, buffer_size - 1);
        return buffer;
    }

    struct iis_app *exact = dictionary_get(app_pools, buffer);
    if (exact && exact->seen)
        return buffer;

    char *suffix = iis_worker_numeric_suffix(buffer);
    if (!suffix)
        return buffer;

    *suffix = '\0';
    struct iis_app *base = dictionary_get(app_pools, buffer);
    if (base && base->seen)
        return buffer;

    strncpyz(buffer, name, buffer_size - 1);
    return buffer;
}

static DICTIONARY *iis_w3svc_worker_instance_names(PERF_DATA_BLOCK *data, PERF_OBJECT_TYPE *object)
{
    DICTIONARY *names = dictionary_create(DICT_OPTION_SINGLE_THREADED);
    if (!names)
        return NULL;

    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < object->NumInstances; i++) {
        pi = perflibForEachInstance(data, object, pi);
        if (!pi)
            break;
        if (!getInstanceName(data, object, pi, windows_shared_buffer, sizeof(windows_shared_buffer)))
            continue;

        uint8_t marker = 1;
        dictionary_set(names, windows_shared_buffer, &marker, sizeof(marker));
    }

    return names;
}

static void
dict_wesvc_w3wp_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct ws3svc_w3wp_data *p = value;
    dictionary_destroy(p->workers);
    perflib_instance_charts_release(&p->charts);
}

static void initialize(void)
{
    // IIS
    web_services = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct web_service));

    dictionary_register_insert_callback(web_services, dict_web_service_insert_cb, NULL);

    // AD (APP_POOL_WAS)
    app_pools = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct iis_app));

    dictionary_register_delete_callback(app_pools, dict_app_pool_delete_cb, NULL);

    w3svc_w3wp_service = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct ws3svc_w3wp_data));

    dictionary_register_insert_callback(w3svc_w3wp_service, dict_wesvc_w3wp_insert_cb, NULL);
    dictionary_register_delete_callback(w3svc_w3wp_service, dict_wesvc_w3wp_delete_cb, NULL);
}

static bool do_web_services(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    do_PerflibWebServiceExtraWeb(pDataBlock, update_every);

    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "Web Service");
    if (!pObjectType)
        return false;

    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi)
            break;

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer)))
            strncpyz(windows_shared_buffer, "[unknown]", sizeof(windows_shared_buffer) - 1);

        // We are not ploting _Total here, because cloud will group the sites
        if (strcasecmp(windows_shared_buffer, "_Total") == 0) {
            continue;
        }

        struct web_service *p = dictionary_set(web_services, windows_shared_buffer, NULL, sizeof(*p));
        for (size_t m = 0; m < WEBSITE_REQUEST_METHODS; m++)
            perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &p->methods[m]);

        struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .pi = pi, .data = p};
        iis_instance_charts_update(&website_set, &p->charts, windows_shared_buffer, &inst, update_every);
    }

    return true;
}

static bool do_app_pool(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    app_pool_snapshot_complete = false;
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "APP_POOL_WAS");
    if (!pObjectType)
        return false;

    perflib_dictionary_mark_unseen(app_pools, offsetof(struct iis_app, seen));

    PERF_INSTANCE_DEFINITION *pi = NULL;
    bool complete = true;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi) {
            complete = false;
            break;
        }

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer))) {
            complete = false;
            continue;
        }

        // We are not ploting _Total here, because cloud will group the sites
        if (strcasecmp(windows_shared_buffer, "_Total") == 0) {
            continue;
        }

        struct iis_app *p = dictionary_set(app_pools, windows_shared_buffer, NULL, sizeof(*p));
        p->seen = true;
        struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .pi = pi, .data = p};
        iis_instance_charts_update(&app_pool_set, &p->charts, windows_shared_buffer, &inst, update_every);
    }

    if (complete) {
        perflib_dictionary_remove_unseen(app_pools, offsetof(struct iis_app, seen));
        app_pool_snapshot_complete = true;
    }

    return true;
}

static bool do_extra_web_service_cache(PERF_DATA_BLOCK *data, int update_every)
{
    do_PerflibWebServiceExtraCache(data, update_every);
    return true;
}

static int iis_web_service(char *name, int update_every, typeof(bool(PERF_DATA_BLOCK *, int)) *routine)
{
    DWORD id = RegistryFindIDByName(name);
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    routine(pDataBlock, update_every);
    return 0;
}

static bool do_W3SCV_W3WP(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "W3SVC_W3WP");
    if (!pObjectType) {
        bool worker_expired = do_PerflibWebServiceExtraWorker(pDataBlock, update_every, NULL);
        if (worker_expired) {
            perflib_dictionary_mark_unseen(w3svc_w3wp_service, offsetof(struct ws3svc_w3wp_data, seen));
            perflib_dictionary_remove_unseen(w3svc_w3wp_service, offsetof(struct ws3svc_w3wp_data, seen));
        }
        return false;
    }

    DICTIONARY *current_worker_instances =
        app_pool_snapshot_complete ? NULL : iis_w3svc_worker_instance_names(pDataBlock, pObjectType);
    do_PerflibWebServiceExtraWorker(pDataBlock, update_every, current_worker_instances);

    perflib_dictionary_mark_unseen(w3svc_w3wp_service, offsetof(struct ws3svc_w3wp_data, seen));

    PERF_INSTANCE_DEFINITION *pi = NULL;
    bool complete = true;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi) {
            complete = false;
            break;
        }

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer))) {
            complete = false;
            continue;
        }
        if (strcasecmp(windows_shared_buffer, "_Total") == 0)
            continue;

        char *app_separator = strchr(windows_shared_buffer, '_');
        if (!app_separator || app_separator == windows_shared_buffer || !app_separator[1])
            continue;
        *app_separator++ = '\0';

        char app[PERFLIB_MAX_NAME_LENGTH];
        if (!iis_worker_app_name(app_separator, windows_shared_buffer, current_worker_instances, app, sizeof(app)))
            continue;

        char worker_name[PERFLIB_MAX_NAME_LENGTH];
        snprintfz(worker_name, sizeof(worker_name), "%s_%s", windows_shared_buffer, app);

        struct ws3svc_w3wp_data *p = dictionary_set(w3svc_w3wp_service, app, NULL, sizeof(*p));
        if (!p->seen) {
            for (size_t n = 0; n < W3SVC_W3WP_COUNTERS; n++) {
                p->counters[n].previous = p->counters[n].current;
                if (!w3svc_w3wp_counter_is_incremental(n))
                    p->counters[n].current = RAW_DATA_EMPTY;
                p->counters[n].updated = false;
            }
            perflib_dictionary_mark_unseen(p->workers, offsetof(PERFLIB_WORKER_STATE, seen));
        }
        p->seen = true;

        PERFLIB_WORKER_STATE *worker = perflib_worker_state_get(p->workers, worker_name, W3SVC_W3WP_COUNTERS);
        if (!worker)
            continue;
        if (worker->seen)
            continue;
        bool *has_sample = perflib_worker_state_has_sample(worker);
        COUNTER_DATA *worker_counters = perflib_worker_state_counters(worker);
        if (!worker->initialized) {
            for (size_t n = 0; n < W3SVC_W3WP_COUNTERS; n++)
                worker_counters[n].key = p->counters[n].key;
            worker->initialized = true;
        }
        worker->seen = true;

        for (size_t n = 0; n < W3SVC_W3WP_COUNTERS; n++) {
            COUNTER_DATA *counter = &p->counters[n];
            COUNTER_DATA *process_counter = &worker_counters[n];
            if (!perflibGetInstanceCounter(pDataBlock, pObjectType, pi, process_counter)) {
                has_sample[n] = false;
                continue;
            }

            perflib_aggregate_instance_sample(
                counter,
                process_counter,
                &has_sample[n],
                w3svc_w3wp_counter_is_incremental(n) ? PERFLIB_AGGREGATE_INCREMENTAL : PERFLIB_AGGREGATE_SUM);
        }
    }

    struct ws3svc_w3wp_data *p;
    dfe_start_write(w3svc_w3wp_service, p)
    {
        if (!p->seen)
            continue;
        struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .data = p};
        iis_instance_charts_update(&w3wp_set, &p->charts, p_dfe.name, &inst, update_every);
    }
    dfe_done(p);

    if (complete) {
        dfe_start_write(w3svc_w3wp_service, p)
        {
            perflib_dictionary_remove_unseen(p->workers, offsetof(PERFLIB_WORKER_STATE, seen));
        }
        dfe_done(p);

        perflib_dictionary_remove_unseen(w3svc_w3wp_service, offsetof(struct ws3svc_w3wp_data, seen));
    }
    if (current_worker_instances)
        dictionary_destroy(current_worker_instances);
    return true;
}

int do_PerflibWebService(int update_every __maybe_unused, usec_t dt __maybe_unused)
{
    static bool initialized = false;

    if (unlikely(!initialized)) {
        initialize();
        initialized = true;
    }

    app_pool_snapshot_complete = false;

    int ret = 0;
#define TOTAL_NUMBER_OF_FAILURES (4)
    if (iis_web_service("Web Service", update_every, do_web_services))
        ret++;
    if (iis_web_service("APP_POOL_WAS", update_every, do_app_pool))
        ret++;
    if (iis_web_service("W3SVC_W3WP", update_every, do_W3SCV_W3WP))
        ret++;
    if (iis_web_service("Web Service Cache", update_every, do_extra_web_service_cache))
        ret++;

    return (ret == TOTAL_NUMBER_OF_FAILURES) ? -1 : 0;
}
