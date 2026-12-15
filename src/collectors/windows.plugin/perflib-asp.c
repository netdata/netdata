// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

// "ASP.NET" object: machine-wide charts, in collection (and creation) order.
static struct perflib_chart aspnet_charts[] = {
    {
        .id = "application_restarts",
        .family = "aspnet",
        .context = "aspnet.application_restarts",
        .title = "Number of times the application has been restarted.",
        .units = "restarts",
        .priority = PRIO_ASPNET_APPLICATION_RESTART,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Application Restarts", "restarts", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "worker_process_restarts",
        .family = "aspnet",
        .context = "aspnet.worker_process_restarts",
        .title = "Number of times a worker process has restarted on the machine.",
        .units = "restarts",
        .priority = PRIO_ASPNET_WORKER_PROCESS_RESTART,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Worker Process Restarts", "restarts", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

// "ASP.NET Applications" object: the charts of every application, in collection (and creation) order.
// Chart ids are "aspnet_app_<application>_<row id>".
static const struct perflib_chart aspnet_app_charts[] = {
    {
        .id = "anonymous_request",
        .family = "aspnet",
        .context = "aspnet.anonymous_request",
        .title = "Number of requests utilizing anonymous authentication.",
        .units = "requests",
        .priority = PRIO_ASPNET_APP_ANONYMOUS_REQUEST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Anonymous Requests/Sec", "request", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "compilation_totals",
        .family = "aspnet",
        .context = "aspnet.compilation_totals",
        .title = "Number of source files dynamically compiled.",
        .units = "compilations",
        .priority = PRIO_ASPNET_APP_COMPILATION_TOTALS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Compilations Total", "compilation", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "errors_during_preprocessing",
        .family = "aspnet",
        .context = "aspnet.errors_during_preprocessing",
        .title = "Errors During Preprocessing.",
        .units = "errors",
        .priority = PRIO_ASPNET_ERRORS_DURING_PREPROCESSING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Errors During Preprocessing", "preprocessing", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "errors_during_compilation",
        .family = "aspnet",
        .context = "aspnet.errors_during_compilation",
        .title = "Errors During Compilation.",
        .units = "errors",
        .priority = PRIO_ASPNET_ERRORS_DURING_COMPILATION,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Errors During Compilation", "compilation", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "errors_during_execution",
        .family = "aspnet",
        .context = "aspnet.errors_during_execution",
        .title = "Errors During Execution.",
        .units = "errors",
        .priority = PRIO_ASPNET_ERRORS_DURING_EXECUTION,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Errors During Execution", "execution", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "errors_during_unhandled_execution",
        .family = "aspnet",
        .context = "aspnet.errors_during_unhandled_execution",
        .title = "Errors Unhandled During Execution.",
        .units = "errors",
        .priority = PRIO_ASPNET_ERRORS_UNHANDLED_EXECUTION_PER_SEC,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Errors Unhandled During Execution/Sec", "unhandled", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "requests_byte_total",
        .family = "aspnet",
        .context = "aspnet.requests_byte_total",
        .title = "Size of responses and request.",
        .units = "bytes",
        .priority = PRIO_ASPNET_REQUESTS_BYTES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Request Bytes In Total", "in", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Request Bytes Out Total", "out", -1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "requests_executing",
        .family = "aspnet",
        .context = "aspnet.requests_executing",
        .title = "The number of requests currently executing.",
        .units = "requests",
        .priority = PRIO_ASPNET_REQUESTS_EXECUTING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests Executing", "executing", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "requests_failed",
        .family = "aspnet",
        .context = "aspnet.requests_failed",
        .title = "Number of failed requests.",
        .units = "requests",
        .priority = PRIO_ASPNET_REQUESTS_FAILED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests Failed", "failed", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "requests_not_found",
        .family = "aspnet",
        .context = "aspnet.requests_not_found",
        .title = "Requests for resources that were not found.",
        .units = "requests",
        .priority = PRIO_ASPNET_REQUESTS_NOT_FOUND,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests Not Found", "not found", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "requests_in_application_queue",
        .family = "aspnet",
        .context = "aspnet.requests_in_application_queue",
        .title = "Requests in the application queue.",
        .units = "requests",
        .priority = PRIO_ASPNET_REQUESTS_IN_APPLICATION_QUEUE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests In Application Queue", "queue", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "requests_not_authorized",
        .family = "aspnet",
        .context = "aspnet.requests_not_authorized",
        .title = "Requests that were not authorized.",
        .units = "requests",
        .priority = PRIO_ASPNET_REQUESTS_NOT_AUTHORIZED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests Not Authorized", "not_authorized", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "requests_timeout",
        .family = "aspnet",
        .context = "aspnet.requests_timeout",
        .title = "Requests that timed out.",
        .units = "requests",
        .priority = PRIO_ASPNET_REQUESTS_TIMEOUT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests Timed Out", "timeout", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "requests_succeeded",
        .family = "aspnet",
        .context = "aspnet.requests_succeeded",
        .title = "Requests that executed successfully.",
        .units = "requests",
        .priority = PRIO_ASPNET_REQUESTS_SUCCEEDED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests Succeeded", "success", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "sessions_active",
        .family = "aspnet",
        .context = "aspnet.sessions_active",
        .title = "Sessions currently active.",
        .units = "sessions",
        .priority = PRIO_ASPNET_SESSIONS_ACTIVE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Sessions Active", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "sessions_abandoned",
        .family = "aspnet",
        .context = "aspnet.sessions_abandoned",
        .title = "Sessions explicitly abandoned.",
        .units = "sessions",
        .priority = PRIO_ASPNET_SESSIONS_ABANDONED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Sessions Abandoned", "abandoned", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "sessions_timed_out",
        .family = "aspnet",
        .context = "aspnet.sessions_timed_out",
        .title = "Sessions timed out.",
        .units = "sessions",
        .priority = PRIO_ASPNET_SESSIONS_TIMEDOUT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Sessions Timed Out", "timed out", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "transactions_aborted",
        .family = "aspnet",
        .context = "aspnet.transactions_aborted",
        .title = "Transactions Aborted",
        .units = "transactions",
        .priority = PRIO_ASPNET_TRANSACTIONS_ABORTED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Transactions Aborted", "aborted", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "transactions_committed",
        .family = "aspnet",
        .context = "aspnet.transactions_committed",
        .title = "Transactions Committed.",
        .units = "transactions",
        .priority = PRIO_ASPNET_TRANSACTIONS_COMMITTED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Transactions Committed", "committed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "transactions_pending",
        .family = "aspnet",
        .context = "aspnet.transactions_pending",
        .title = "Transactions Pending.",
        .units = "transactions",
        .priority = PRIO_ASPNET_TRANSACTIONS_PENDING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Transactions Pending", "pending", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "transactions_per_sec",
        .family = "aspnet",
        .context = "aspnet.transactions_per_sec",
        .title = "Transactions Started.",
        .units = "transactions",
        .priority = PRIO_ASPNET_TRANSACTIONS_PER_SEC,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Transactions/Sec", "transactions", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "events_raised_per_sec",
        .family = "aspnet",
        .context = "aspnet.events_raised_per_sec",
        .title = "Instrumentation events.",
        .units = "events",
        .priority = PRIO_ASPNET_EVENTS_RAISED_PER_SEC,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Events Raised/Sec", "raised", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "error_events_raised_per_sec",
        .family = "aspnet",
        .context = "aspnet.error_events_raised_per_sec",
        .title = "Runtime error events raised.",
        .units = "errors",
        .priority = PRIO_ASPNET_ERROR_EVENTS_RAISED_PER_SEC,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Error Events Raised/Sec", "events", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "events_audit_success",
        .family = "aspnet",
        .context = "aspnet.events_audit_success",
        .title = "Audit successes in the application.",
        .units = "errors",
        .priority = PRIO_ASPNET_AUDIT_SUCCESS_EVENTS_RAISED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Audit Success Events Raised", "events", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "events_audit_failure",
        .family = "aspnet",
        .context = "aspnet.events_audit_failure",
        .title = "Audit Failure Events Raised",
        .units = "failures",
        .priority = PRIO_ASPNET_AUDIT_FAILURES_EVENTS_RAISED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Audit Failure Events Raised", "audit", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "membership_auth_success",
        .family = "aspnet",
        .context = "aspnet.membership_auth_success",
        .title = "Membership Authentication Success.",
        .units = "auth",
        .priority = PRIO_ASPNET_MEMBERSHIP_AUTHENTICATION_SUCCESS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Membership Authentication Success", "success", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "membership_auth_failure",
        .family = "aspnet",
        .context = "aspnet.membership_auth_failure",
        .title = "Membership Authentication Failure.",
        .units = "auth",
        .priority = PRIO_ASPNET_MEMBERSHIP_AUTHENTICATION_FAILURE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Membership Authentication Failure", "failure", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "form_authentication_success",
        .family = "aspnet",
        .context = "aspnet.form_authentication_success",
        .title = "Forms Authentication Success.",
        .units = "auth",
        .priority = PRIO_ASPNET_FORM_AUTHENTICATION_SUCCESS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Forms Authentication Success", "success", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "form_authentication_failure",
        .family = "aspnet",
        .context = "aspnet.form_authentication_failure",
        .title = "Forms Authentication Failure.",
        .units = "auth",
        .priority = PRIO_ASPNET_FORM_AUTHENTICATION_FAILURE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Forms Authentication Failure", "failure", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

static const struct perflib_instance_chart_set aspnet_app_set = PERFLIB_INSTANCE_CHART_SET(
    aspnet_app_charts,
    .type = "aspnet",
    .module = "PerflibASP",
    .id_prefix = "aspnet_app_",
    .label_key = "aspnet_app");

struct aspnet_app {
    struct perflib_instance_charts charts;
};

static DICTIONARY *aspnet_apps;

static void initialize(void)
{
    aspnet_apps = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct aspnet_app));
}

static void netdata_aspnet_global_objects(PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType, int update_every)
{
    perflib_charts_collect(
        aspnet_charts,
        _countof(aspnet_charts),
        "aspnet",
        "PerflibASP",
        pDataBlock,
        pObjectType,
        perflibGetObjectCounter,
        update_every);
}

static void netdata_aspnet_apps_objects(PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType, int update_every)
{
    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi)
            break;

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer)))
            strncpyz(windows_shared_buffer, "[unknown]", sizeof(windows_shared_buffer) - 1);

        if (strcasecmp(windows_shared_buffer, "__Total__") == 0)
            continue;

        struct aspnet_app *aa = dictionary_set(aspnet_apps, windows_shared_buffer, NULL, sizeof(*aa));
        if (!aa)
            continue;

        struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .pi = pi, .data = aa};
        perflib_instance_charts_collect(
            &aspnet_app_set, &aa->charts, windows_shared_buffer, windows_shared_buffer, &inst, update_every);
    }
}

static struct aspnet_objects {
    void (*fnct)(PERF_DATA_BLOCK *, PERF_OBJECT_TYPE *, int);
    char *object;
} asp_obj[] = {
    {.fnct = netdata_aspnet_global_objects, .object = "ASP.NET"},
    {.fnct = netdata_aspnet_apps_objects, .object = "ASP.NET Applications"},

    // This is the end of the loop
    {.fnct = NULL, .object = NULL}
};

int do_PerflibASP(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;

    if (unlikely(!initialized)) {
        initialize();
        initialized = true;
    }

    for (LONG i = 0; asp_obj[i].fnct; i++) {
        DWORD id = RegistryFindIDByName(asp_obj[i].object);
        if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
            continue;

        PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
        if (!pDataBlock)
            continue;

        PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, asp_obj[i].object);
        if (!pObjectType)
            continue;

        asp_obj[i].fnct(pDataBlock, pObjectType, update_every);
    }

    return 0;
}
