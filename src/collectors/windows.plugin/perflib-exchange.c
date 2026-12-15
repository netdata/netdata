// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

static void exchange_instance_chart_id(
    char *id, size_t size, const char *group, const char *instance, const char *metric)
{
    char sanitized[RRD_ID_LENGTH_MAX + 1];
    snprintfz(sanitized, sizeof(sanitized), "%s", instance);
    netdata_fix_chart_id(sanitized);

    // Reserve the chart type, metric, and raw-name hash even when the source name is long.
    size_t id_limit = RRD_ID_LENGTH_MAX - strlen("exchange.");
    if (size > id_limit)
        size = id_limit;
    size_t reserved = strlen("exchange_") + strlen(group) + strlen(metric) + 3 + 16 + 1;
    size_t instance_length = size > reserved ? size - reserved : 0;
    XXH64_hash_t hash = XXH3_64bits(instance, strlen(instance));
    snprintfz(
        id,
        size,
        "exchange_%s_%.*s_%s_%016llx",
        group,
        (int)instance_length,
        sanitized,
        metric,
        (unsigned long long)hash);
}

// Per-instance chart ids keep their hashed form: the set's id_prefix is the group, the row id the metric.
static void exchange_chart_id(
    const struct perflib_instance_chart_set *set,
    const struct perflib_chart *chart,
    const char *instance_id,
    char *id,
    size_t size)
{
    exchange_instance_chart_id(id, size, set->id_prefix, instance_id, chart->id);
}

#define EXCHANGE_TIME_PRECISION 1000000

static bool exchange_ldap_time_microseconds(const COUNTER_DATA *counter, collected_number *value)
{
    switch (counter->current.CounterType) {
        case PERF_AVERAGE_TIMER:
        case PERF_AVERAGE_BULK: {
            // Both types yield milliseconds: timer ticks are converted, bulk sums are provider milliseconds.
            // Idle intervals report 0, like the disk average charts.
            double milliseconds;
            bool valid = counter->current.CounterType == PERF_AVERAGE_TIMER ?
                             perflib_average_timer_ms(counter, &milliseconds) :
                             perflib_average_bulk(counter, &milliseconds);
            if (!valid)
                return false;

            double microseconds = milliseconds * 1000.0;
            if (microseconds > (double)INT64_MAX)
                return false;

            *value = (collected_number)microseconds;
            return true;
        }

        case PERF_COUNTER_RAWCOUNT:
        case PERF_COUNTER_LARGE_RAWCOUNT:
            if (counter->current.Data > (uint64_t)INT64_MAX / 1000)
                return false;

            *value = (collected_number)(counter->current.Data * 1000);
            return true;

        default:
            return false;
    }
}

static bool exchange_ldap_time_values(
    const struct perflib_chart *chart __maybe_unused,
    const struct perflib_instance *inst __maybe_unused,
    COUNTER_DATA *counters,
    collected_number *values)
{
    return exchange_ldap_time_microseconds(&counters[0], &values[0]);
}

// An LDAP time counter is an average; its base, which perflib keeps in Time, counts the operations.
static bool exchange_ldap_operations_values(
    const struct perflib_chart *chart __maybe_unused,
    const struct perflib_instance *inst __maybe_unused,
    COUNTER_DATA *counters,
    collected_number *values)
{
    if (counters[0].current.CounterType != PERF_AVERAGE_TIMER && counters[0].current.CounterType != PERF_AVERAGE_BULK)
        return false;

    values[0] = (collected_number)counters[0].current.Time;
    return true;
}

// dimensions: active, paused
static bool exchange_workload_activity_values(
    const struct perflib_chart *chart __maybe_unused,
    const struct perflib_instance *inst __maybe_unused,
    COUNTER_DATA *counters,
    collected_number *values)
{
    bool active = (bool)counters[0].current.Data;
    values[0] = (collected_number)active;
    values[1] = (collected_number)!active;
    return true;
}

static const struct perflib_chart exchange_ad_access_charts[] = {
    {
        .id = "ldap_read_time_sec",
        .family = "ad_access",
        .context = "exchange.ldap_read_time_sec",
        .title = "Time to send an LDAP read request and receive a response.",
        .units = "seconds",
        .priority = PRIO_EXCHANGE_LDAP_READ_TIME,
        .chart_type = RRDSET_TYPE_LINE,
        .instance_values = exchange_ldap_time_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Read Time", "read", 1, EXCHANGE_TIME_PRECISION, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "ldap_read_operations_total",
        .family = "ad_access",
        .context = "exchange.ldap_read_operations_total",
        .title = "LDAP read operations.",
        .units = "operations/s",
        .priority = PRIO_EXCHANGE_LDAP_READ_OPERATIONS,
        .chart_type = RRDSET_TYPE_LINE,
        .instance_values = exchange_ldap_operations_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Read Time", "operations", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "ldap_search_time_sec",
        .family = "ad_access",
        .context = "exchange.ldap_search_time_sec",
        .title = "Time to send an LDAP search request and receive a response.",
        .units = "seconds",
        .priority = PRIO_EXCHANGE_LDAP_SEARCH_TIME,
        .chart_type = RRDSET_TYPE_LINE,
        .instance_values = exchange_ldap_time_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Search Time", "search", 1, EXCHANGE_TIME_PRECISION, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "ldap_search_operations_total",
        .family = "ad_access",
        .context = "exchange.ldap_search_operations_total",
        .title = "LDAP search operations.",
        .units = "operations/s",
        .priority = PRIO_EXCHANGE_LDAP_SEARCH_OPERATIONS,
        .chart_type = RRDSET_TYPE_LINE,
        .instance_values = exchange_ldap_operations_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Search Time", "operations", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "ldap_write_time_sec",
        .family = "ad_access",
        .context = "exchange.ldap_write_time_sec",
        .title = "Time to send an LDAP add, modify, or delete request and receive a response.",
        .units = "seconds",
        .priority = PRIO_EXCHANGE_LDAP_WRITE_TIME,
        .chart_type = RRDSET_TYPE_LINE,
        .instance_values = exchange_ldap_time_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Write Time", "write", 1, EXCHANGE_TIME_PRECISION, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "ldap_write_operations_total",
        .family = "ad_access",
        .context = "exchange.ldap_write_operations_total",
        .title = "LDAP write operations.",
        .units = "operations/s",
        .priority = PRIO_EXCHANGE_LDAP_WRITE_OPERATIONS,
        .chart_type = RRDSET_TYPE_LINE,
        .instance_values = exchange_ldap_operations_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Write Time", "operations", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static const struct perflib_chart exchange_proxy_charts[] = {
    {
        .id = "avg_auth_latency",
        .family = "proxy",
        .context = "exchange.http_proxy_avg_auth_latency",
        .title = "Average time spent authenticating CAS requests.",
        .units = "seconds",
        .priority = PRIO_EXCHANGE_PROXY_AVG_AUTH_LATENCY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Average Authentication Latency", "latency", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "avg_cas_processing_latency_sec",
        .family = "proxy",
        .context = "exchange.http_proxy_avg_cas_processing_latency_sec",
        .title = "Average latency (sec) of CAS processing time.",
        .units = "seconds",
        .priority = PRIO_EXCHANGE_PROXY_AVG_CAS_PROCESSING_LATENCY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Average ClientAccess Server Processing Latency", "latency", 1, 1000, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "mailbox_proxy_failure_rate",
        .family = "proxy",
        .context = "exchange.http_proxy_mailbox_proxy_failure_rate",
        .title = "Percentage of failures between this CAS and MBX servers.",
        .units = "percentage",
        .priority = PRIO_EXCHANGE_PROXY_MAILBOX_PROXY_FAILURE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Mailbox Server Proxy Failure Rate", "failures", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "mailbox_server_locator_avg_latency_sec",
        .family = "proxy",
        .context = "exchange.http_proxy_mailbox_server_locator_avg_latency_sec",
        .title = "Average latency of MailboxServerLocator web service calls.",
        .units = "seconds",
        .priority = PRIO_EXCHANGE_PROXY_SERVER_LOCATOR_AVG_LATENCY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("MailboxServerLocator Average Latency (Moving Average)", "latency", 1, 1000, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "outstanding_proxy_requests",
        .family = "proxy",
        .context = "exchange.http_proxy_outstanding_proxy_requests",
        .title = "Concurrent outstanding proxy requests.",
        .units = "requests",
        .priority = PRIO_EXCHANGE_PROXY_OUTSTANDING_PROXY_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Outstanding Proxy Requests", "requests", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "requests_total",
        .family = "proxy",
        .context = "exchange.http_proxy_requests",
        .title = "Number of proxy requests processed each second.",
        .units = "requests/s",
        .priority = PRIO_EXCHANGE_PROXY_REQUESTS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Proxy Requests/Sec", "requests", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static const struct perflib_chart exchange_workload_charts[] = {
    {
        .id = "tasks",
        .family = "workload",
        .context = "exchange.workload_active_tasks",
        .title = "Workload active tasks.",
        .units = "tasks",
        .priority = PRIO_EXCHANGE_WORKLOAD_ACTIVE_TASKS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("ActiveTasks", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "completed_tasks",
        .family = "workload",
        .context = "exchange.workload_completed_tasks",
        .title = "Workload completed tasks.",
        .units = "tasks/s",
        .priority = PRIO_EXCHANGE_WORKLOAD_COMPLETE_TASKS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("CompletedTasks", "completed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "queued_tasks",
        .family = "workload",
        .context = "exchange.workload_queued_tasks",
        .title = "Workload queued tasks.",
        .units = "tasks",
        .priority = PRIO_EXCHANGE_WORKLOAD_QUEUE_TASKS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("QueuedTasks", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "yielded_tasks",
        .family = "workload",
        .context = "exchange.workload_yielded_tasks",
        .title = "Workload yielded tasks.",
        .units = "tasks/s",
        .priority = PRIO_EXCHANGE_WORKLOAD_YIELDED_TASKS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("YieldedTasks", "yielded", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "activity_status",
        .family = "workload",
        .context = "exchange.workload_activity_status",
        .title = "Workload activity status.",
        .units = "status",
        .priority = PRIO_EXCHANGE_WORKLOAD_ACTIVITY,
        .chart_type = RRDSET_TYPE_LINE,
        .instance_values = exchange_workload_activity_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("Active", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM(NULL, "paused", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

static const struct perflib_chart exchange_queue_charts[] = {
    {
        .id = "active_mailbox_delivery",
        .family = "queue",
        .context = "exchange.transport_queues_active_mail_box_delivery",
        .title = "Active Mailbox Delivery Queue length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_ACTIVE_MAILBOX_DELIVERY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Active Mailbox Delivery Queue Length", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "external_active_remote_delivery",
        .family = "queue",
        .context = "exchange.transport_queues_external_active_remote_delivery",
        .title = "External Active Remote Delivery Queue length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_EXTERNAL_ACTIVE_REMOTE_DELIVERY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("External Active Remote Delivery Queue Length", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "external_largest_delivery",
        .family = "queue",
        .context = "exchange.transport_queues_external_largest_delivery",
        .title = "External Largest Delivery Queue length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_EXTERNAL_LARGEST_DELIVERY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("External Largest Delivery Queue Length", "largest", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "internal_active_remote_delivery",
        .family = "queue",
        .context = "exchange.transport_queues_internal_active_remote_delivery",
        .title = "Internal Active Remote Delivery Queue length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_INTERNAL_ACTIVE_REMOTE_DELIVERY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Internal Active Remote Delivery Queue Length", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "internal_largest_delivery",
        .family = "queue",
        .context = "exchange.transport_queues_internal_largest_delivery",
        .title = "Internal Largest Delivery Queue length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_INTERNAL_LARGEST_DELIVERY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Internal Largest Delivery Queue Length", "largest", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "retry_mailbox_delivery",
        .family = "queue",
        .context = "exchange.transport_queues_retry_mailbox_delivery",
        .title = "Retry Mailbox Delivery Queue length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_RETRY_MAILBOX_DELIVERY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Retry Mailbox Delivery Queue Length", "retry", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "unreachable",
        .family = "queue",
        .context = "exchange.transport_queues_unreachable",
        .title = "Unreachable Queue length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_UNREACHABLE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Unreachable Queue Length", "unreachable", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "poison",
        .family = "queue",
        .context = "exchange.transport_queues_poison",
        .title = "Poison Queue Length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_POISON,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Poison Queue Length", "poison", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "messages_queued_for_delivery_total",
        .family = "queue",
        .context = "exchange.transport_queues_messages_queued_for_delivery_total",
        .title = "Messages queued for delivery.",
        .units = "messages/s",
        .priority = PRIO_EXCHANGE_QUEUE_MESSAGES_QUEUED_FOR_DELIVERY_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Messages Queued For Delivery Total", "queued", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "messages_submitted_total",
        .family = "queue",
        .context = "exchange.transport_queues_messages_submitted_total",
        .title = "Messages submitted.",
        .units = "messages/s",
        .priority = PRIO_EXCHANGE_QUEUE_MESSAGES_SUBMITTED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Messages Submitted Total", "submitted", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "messages_delayed_total",
        .family = "queue",
        .context = "exchange.transport_queues_messages_delayed_total",
        .title = "Messages delayed.",
        .units = "messages/s",
        .priority = PRIO_EXCHANGE_QUEUE_MESSAGES_DELAYED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Messages Delayed Total", "delayed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "messages_completed_delivery_total",
        .family = "queue",
        .context = "exchange.transport_queues_messages_completed_delivery_total",
        .title = "Messages completed delivery.",
        .units = "messages/s",
        .priority = PRIO_EXCHANGE_QUEUE_MESSAGES_COMPLETED_DELIVERY_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Messages Completed Delivery Total", "delivered", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "aggregate_shadow_queue_length",
        .family = "queue",
        .context = "exchange.transport_queues_aggregate_shadow_queue_length",
        .title = "Current number of messages in shadow queues.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_AGGREGATE_SHADOW_QUEUE_LENGTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Aggregate Shadow Queue Length", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "submission_queue_length",
        .family = "queue",
        .context = "exchange.transport_queues_submission_queue_length",
        .title = "Submission Queue Length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_SUBMISSION_QUEUE_LENGTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Submission Queue Length", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "delay_queue_length",
        .family = "queue",
        .context = "exchange.transport_queues_delay_queue_length",
        .title = "Delay Queue Length.",
        .units = "messages",
        .priority = PRIO_EXCHANGE_QUEUE_DELAY_QUEUE_LENGTH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Delay Queue Length", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "items_completed_delivery_total",
        .family = "queue",
        .context = "exchange.transport_queues_items_completed_delivery_total",
        .title = "Items completed delivery.",
        .units = "items/s",
        .priority = PRIO_EXCHANGE_QUEUE_ITEMS_COMPLETED_DELIVERY_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Items Completed Delivery Total", "completed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "items_queued_for_delivery_expired_total",
        .family = "queue",
        .context = "exchange.transport_queues_items_queued_for_delivery_expired_total",
        .title = "Items queued for delivery that expired.",
        .units = "items/s",
        .priority = PRIO_EXCHANGE_QUEUE_ITEMS_QUEUED_FOR_DELIVERY_EXPIRED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Items Queued For Delivery Expired Total", "expired", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "items_queued_for_delivery_total",
        .family = "queue",
        .context = "exchange.transport_queues_items_queued_for_delivery_total",
        .title = "Items queued for delivery.",
        .units = "items/s",
        .priority = PRIO_EXCHANGE_QUEUE_ITEMS_QUEUED_FOR_DELIVERY_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Items Queued For Delivery Total", "queued", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "items_resubmitted_total",
        .family = "queue",
        .context = "exchange.transport_queues_items_resubmitted_total",
        .title = "Items resubmitted.",
        .units = "items/s",
        .priority = PRIO_EXCHANGE_QUEUE_ITEMS_RESUBMITTED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Items Resubmitted Total", "resubmitted", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

#define EXCHANGE_INSTANCE_CHART_SET(table, group, label)                                                               \
    PERFLIB_INSTANCE_CHART_SET(                                                                                        \
        table,                                                                                                         \
        .type = "exchange",                                                                                            \
        .module = "PerflibExchange",                                                                                   \
        .id_prefix = (group),                                                                                          \
        .label_key = (label),                                                                                          \
        .chart_id = exchange_chart_id)

static const struct perflib_instance_chart_set exchange_ad_access_set =
    EXCHANGE_INSTANCE_CHART_SET(exchange_ad_access_charts, "ad_access", "process");
static const struct perflib_instance_chart_set exchange_proxy_set =
    EXCHANGE_INSTANCE_CHART_SET(exchange_proxy_charts, "proxy", "http_proxy");
static const struct perflib_instance_chart_set exchange_workload_set =
    EXCHANGE_INSTANCE_CHART_SET(exchange_workload_charts, "workload", "workload");
static const struct perflib_instance_chart_set exchange_queue_set =
    EXCHANGE_INSTANCE_CHART_SET(exchange_queue_charts, "transport_queues", "priority");

// The dictionary value of every per-instance object.
struct exchange_instance {
    usec_t last_collected;
    struct perflib_instance_charts charts;
};

// ADAccess processes also keep two charts outside the table: their algorithm and divisor follow the counter type,
// decided when the chart is created.
struct exchange_ad_access_process {
    struct exchange_instance instance; // first: the shared instance loop sees it as struct exchange_instance

    RRDSET *st_exchange_ldap_timeout_errors;
    RRDSET *st_exchange_ldap_long_running_ops;

    RRDDIM *rd_exchange_ldap_timeout_errors;
    RRDDIM *rd_exchange_ldap_long_running_ops;

    COUNTER_DATA exchangeLDAPTimeoutErrors;
    COUNTER_DATA exchangeLDAPLongRunningOps;
};

static bool exchange_ldap_rate_format(
    const COUNTER_DATA *counter, bool source_per_minute, RRD_ALGORITHM *algorithm, collected_number *divider)
{
    switch (counter->current.CounterType) {
        case PERF_COUNTER_COUNTER:
        case PERF_COUNTER_BULK_COUNT:
        case PERF_SAMPLE_COUNTER:
            *algorithm = RRD_ALGORITHM_INCREMENTAL;
            *divider = 1;
            return true;

        case PERF_COUNTER_RAWCOUNT:
        case PERF_COUNTER_LARGE_RAWCOUNT:
            *algorithm = RRD_ALGORITHM_ABSOLUTE;
            // Raw values retain the provider's per-minute unit; cumulative values above become per-second rates.
            *divider = source_per_minute ? 60 : 1;
            return true;

        default:
            return false;
    }
}

static void netdata_exchange_ldap_timeout_errors(struct exchange_ad_access_process *ea, char *process, int update_every)
{
    RRD_ALGORITHM algorithm;
    collected_number divider;
    if (!exchange_ldap_rate_format(&ea->exchangeLDAPTimeoutErrors, false, &algorithm, &divider))
        return;

    if (unlikely(!ea->st_exchange_ldap_timeout_errors)) {
        char id[RRD_ID_LENGTH_MAX + 1];
        exchange_instance_chart_id(id, sizeof(id), "ad_access", process, "ldap_timeout_errors_total");

        ea->st_exchange_ldap_timeout_errors = rrdset_create_localhost(
            "exchange",
            id,
            NULL,
            "ad_access",
            "exchange.ldap_timeout_errors_total",
            "LDAP timeout errors.",
            "errors/s",
            PLUGIN_WINDOWS_NAME,
            "PerflibExchange",
            PRIO_EXCHANGE_LDAP_TIMEOUT_ERRORS,
            update_every,
            RRDSET_TYPE_LINE);

        ea->rd_exchange_ldap_timeout_errors =
            rrddim_add(ea->st_exchange_ldap_timeout_errors, "timeouts", NULL, 1, divider, algorithm);

        rrdlabels_add(ea->st_exchange_ldap_timeout_errors->rrdlabels, "process", process, RRDLABEL_SRC_AUTO);
    }

    rrddim_set_by_pointer(
        ea->st_exchange_ldap_timeout_errors,
        ea->rd_exchange_ldap_timeout_errors,
        (collected_number)ea->exchangeLDAPTimeoutErrors.current.Data);
    rrdset_done(ea->st_exchange_ldap_timeout_errors);
}

static void netdata_exchange_ldap_long_running_ops(
    struct exchange_ad_access_process *ea, char *process, int update_every)
{
    RRD_ALGORITHM algorithm;
    collected_number divider;
    if (!exchange_ldap_rate_format(&ea->exchangeLDAPLongRunningOps, true, &algorithm, &divider))
        return;

    if (unlikely(!ea->st_exchange_ldap_long_running_ops)) {
        char id[RRD_ID_LENGTH_MAX + 1];
        exchange_instance_chart_id(id, sizeof(id), "ad_access", process, "ldap_long_running_ops_per_sec");

        ea->st_exchange_ldap_long_running_ops = rrdset_create_localhost(
            "exchange",
            id,
            NULL,
            "ad_access",
            "exchange.ldap_long_running_ops_per_sec",
            "Long running LDAP operations.",
            "operations/s",
            PLUGIN_WINDOWS_NAME,
            "PerflibExchange",
            PRIO_EXCHANGE_LDAP_LONG_RUNNING_OPS,
            update_every,
            RRDSET_TYPE_LINE);

        ea->rd_exchange_ldap_long_running_ops =
            rrddim_add(ea->st_exchange_ldap_long_running_ops, "operations", NULL, 1, divider, algorithm);

        rrdlabels_add(ea->st_exchange_ldap_long_running_ops->rrdlabels, "process", process, RRDLABEL_SRC_AUTO);
    }

    rrddim_set_by_pointer(
        ea->st_exchange_ldap_long_running_ops,
        ea->rd_exchange_ldap_long_running_ops,
        (collected_number)ea->exchangeLDAPLongRunningOps.current.Data);
    rrdset_done(ea->st_exchange_ldap_long_running_ops);
}

static void exchange_ad_access_rates(
    void *value,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    PERF_INSTANCE_DEFINITION *pi,
    char *process,
    int update_every)
{
    struct exchange_ad_access_process *ea = value;

    if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &ea->exchangeLDAPTimeoutErrors))
        netdata_exchange_ldap_timeout_errors(ea, process, update_every);

    if (perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &ea->exchangeLDAPLongRunningOps))
        netdata_exchange_ldap_long_running_ops(ea, process, update_every);
}

static void dict_exchange_insert_ad_access_cb(
    const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct exchange_ad_access_process *ea = value;
    ea->exchangeLDAPTimeoutErrors.key = "LDAP Timeout Errors/sec";
    ea->exchangeLDAPLongRunningOps.key = "Long Running LDAP Operations/min";
}

static void dict_exchange_delete_ad_access_cb(
    const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct exchange_ad_access_process *ea = value;
    perflib_instance_charts_release(&ea->instance.charts);
    rrdset_is_obsolete___safe_from_collector_thread(ea->st_exchange_ldap_timeout_errors);
    rrdset_is_obsolete___safe_from_collector_thread(ea->st_exchange_ldap_long_running_ops);
}

static void dict_exchange_delete_instance_cb(
    const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct exchange_instance *ei = value;
    perflib_instance_charts_release(&ei->charts);
}

// One per-instance perflib object: its chart set and the dictionary of its instances.
struct exchange_instances {
    const struct perflib_instance_chart_set *set;
    size_t value_size;
    const char *skip; // an instance name skipped besides _Total; NULL: none
    void (*insert_cb)(const DICTIONARY_ITEM *item, void *value, void *data);
    void (*delete_cb)(const DICTIONARY_ITEM *item, void *value, void *data);
    // charts outside the set, after the set's charts of each instance
    void (*extra)(
        void *value,
        PERF_DATA_BLOCK *pDataBlock,
        PERF_OBJECT_TYPE *pObjectType,
        PERF_INSTANCE_DEFINITION *pi,
        char *name,
        int update_every);
    DICTIONARY *dict;
};

static struct exchange_instances exchange_ad_access = {
    .set = &exchange_ad_access_set,
    .value_size = sizeof(struct exchange_ad_access_process),
    .insert_cb = dict_exchange_insert_ad_access_cb,
    .delete_cb = dict_exchange_delete_ad_access_cb,
    .extra = exchange_ad_access_rates,
};

static struct exchange_instances exchange_proxies = {
    .set = &exchange_proxy_set,
    .value_size = sizeof(struct exchange_instance),
    .delete_cb = dict_exchange_delete_instance_cb,
};

static struct exchange_instances exchange_workloads = {
    .set = &exchange_workload_set,
    .value_size = sizeof(struct exchange_instance),
    .delete_cb = dict_exchange_delete_instance_cb,
};

static struct exchange_instances exchange_queues = {
    .set = &exchange_queue_set,
    .value_size = sizeof(struct exchange_instance),
    .skip = "total",
    .delete_cb = dict_exchange_delete_instance_cb,
};

static void exchange_instances_collect(
    struct exchange_instances *ex,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    int update_every)
{
    if (unlikely(!ex->dict)) {
        ex->dict =
            dictionary_create_advanced(DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, ex->value_size);
        if (ex->insert_cb)
            dictionary_register_insert_callback(ex->dict, ex->insert_cb, NULL);
        dictionary_register_delete_callback(ex->dict, ex->delete_cb, NULL);
    }

    usec_t now_ut = now_monotonic_usec();
    bool complete = true;
    PERF_INSTANCE_DEFINITION *pi = NULL;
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

        if (strcasecmp(windows_shared_buffer, "_Total") == 0 ||
            (ex->skip && strcasecmp(windows_shared_buffer, ex->skip) == 0))
            continue;

        struct exchange_instance *ei = dictionary_set(ex->dict, windows_shared_buffer, NULL, ex->value_size);
        if (!ei) {
            complete = false;
            continue;
        }
        ei->last_collected = now_ut;

        struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .pi = pi, .data = ei};
        perflib_instance_charts_collect(
            ex->set, &ei->charts, windows_shared_buffer, windows_shared_buffer, &inst, update_every);

        if (ex->extra)
            ex->extra(ei, pDataBlock, pObjectType, pi, windows_shared_buffer, update_every);
    }

    if (complete)
        perflib_dictionary_remove_stale(ex->dict, offsetof(struct exchange_instance, last_collected), now_ut, false);
}

static struct perflib_chart exchange_owa_charts[] = {
    {
        .id = "owa_current_unique_users",
        .family = "owa",
        .context = "exchange.owa_current_unique_users",
        .title = "Unique users currently logged on to Outlook Web App",
        .units = "users",
        .priority = PRIO_EXCHANGE_OWA_UNIQUE_USERS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Current Unique Users", "logged-in", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "owa_requests_total",
        .family = "owa",
        .context = "exchange.owa_requests_total",
        .title = "Requests handled by Outlook Web App.",
        .units = "requests/s",
        .priority = PRIO_EXCHANGE_OWA_REQUESTS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests/sec", "handled", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static struct perflib_chart exchange_activesync_charts[] = {
    {
        .id = "activesync_ping_cmds_pending",
        .family = "sync",
        .context = "exchange.activesync_ping_cmds_pending",
        .title = "Ping commands pending in queue.",
        .units = "commands",
        .priority = PRIO_EXCHANGE_ACTIVE_SYNC_PING_CMDS_PENDING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Ping Commands Pending", "pending", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "activesync_sync_cmds",
        .family = "sync",
        .context = "exchange.activesync_sync_cmds",
        .title = "Sync commands processed.",
        .units = "commands/s",
        .priority = PRIO_EXCHANGE_ACTIVE_SYNC_CMDS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Sync Commands/sec", "processed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "activesync_requests",
        .family = "sync",
        .context = "exchange.activesync_requests",
        .title = "HTTP requests received from ASP.NET.",
        .units = "requests/s",
        .priority = PRIO_EXCHANGE_ACTIVE_SYNC_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests/sec", "received", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static struct perflib_chart exchange_autodiscover_charts[] = {
    {
        .id = "autodiscover_requests",
        .family = "requests",
        .context = "exchange.autodiscover_requests",
        .title = "Autodiscover service requests processed.",
        .units = "requests/s",
        .priority = PRIO_EXCHANGE_AUTO_DISCOVER_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Requests/sec", "processed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static struct perflib_chart exchange_availability_charts[] = {
    {
        .id = "avail_service_requests",
        .family = "requests",
        .context = "exchange.avail_service_requests",
        .title = "Requests serviced.",
        .units = "requests/s",
        .priority = PRIO_EXCHANGE_AUTO_AVAILABILITY_SERVICES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Availability Requests (sec)", "serviced", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static struct perflib_chart exchange_mapihttp_charts[] = {
    {
        .id = "mapihttp_emsmdb_active_user_count",
        .family = "mapihttp",
        .context = "exchange.mapihttp_emsmdb_active_user_count",
        .title = "Unique MAPI HTTP EMSMDB users active in the last 2 minutes.",
        .units = "users",
        .priority = PRIO_EXCHANGE_MAPIHTTP_ACTIVE_USER_COUNT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Active User Count", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

static struct perflib_chart exchange_rpc_charts[] = {
    {
        .id = "rpc_avg_latency",
        .family = "rpc",
        .context = "exchange.rpc_avg_latency",
        .title = "Average latency.",
        .units = "seconds",
        .priority = PRIO_EXCHANGE_RPC_AVG_LATENCY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("RPC Averaged Latency", "latency", 1, 1000, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "rpc_requests_total",
        .family = "rpc",
        .context = "exchange.rpc_requests",
        .title = "Clients requests currently being processed.",
        .units = "requests",
        .priority = PRIO_EXCHANGE_RPC_REQUESTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("RPC Requests", "processed", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "rpc_active_user",
        .family = "rpc",
        .context = "exchange.rpc_active_user",
        .title = "Active unique users in the last 2 minutes.",
        .units = "users",
        .priority = PRIO_EXCHANGE_RPC_ACTIVE_USERS_COUNT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Active User Count", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "rpc_connection",
        .family = "rpc",
        .context = "exchange.rpc_connection",
        .title = "Client connections.",
        .units = "connections",
        .priority = PRIO_EXCHANGE_RPC_CONNECTION_COUNT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Connection Count", "connections", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "rpc_operations",
        .family = "rpc",
        .context = "exchange.rpc_operations",
        .title = "RPC operations.",
        .units = "operations/s",
        .priority = PRIO_EXCHANGE_RPC_OPERATIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("RPC Operations/sec", "operations", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "rpc_user",
        .family = "rpc",
        .context = "exchange.rpc_user_count",
        .title = "RPC users.",
        .units = "users",
        .priority = PRIO_EXCHANGE_RPC_USER_COUNT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("User Count", "users", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};
// One perflib object per row: object-scope charts in .charts, or per-instance charts in .instances.
static struct exchange_object {
    const char *object;
    struct perflib_chart *charts;
    size_t count;
    struct exchange_instances *instances;
} exchange_objects[] = {
    {.object = "MSExchange OWA", .charts = exchange_owa_charts, .count = _countof(exchange_owa_charts)},
    {.object = "MSExchange ActiveSync",
     .charts = exchange_activesync_charts,
     .count = _countof(exchange_activesync_charts)},
    {.object = "MSExchange ADAccess Processes", .instances = &exchange_ad_access},
    {.object = "MSExchangeAutodiscover",
     .charts = exchange_autodiscover_charts,
     .count = _countof(exchange_autodiscover_charts)},
    {.object = "MSExchange Availability Service",
     .charts = exchange_availability_charts,
     .count = _countof(exchange_availability_charts)},
    {.object = "MSExchange MapiHttp Emsmdb",
     .charts = exchange_mapihttp_charts,
     .count = _countof(exchange_mapihttp_charts)},
    {.object = "MSExchange RpcClientAccess", .charts = exchange_rpc_charts, .count = _countof(exchange_rpc_charts)},
    {.object = "MSExchange HttpProxy", .instances = &exchange_proxies},
    {.object = "MSExchange WorkloadManagement Workloads", .instances = &exchange_workloads},
    {.object = "MSExchangeTransport Queues", .instances = &exchange_queues},
};

int do_PerflibExchange(int update_every, usec_t dt __maybe_unused)
{
    for (size_t i = 0; i < _countof(exchange_objects); i++) {
        struct exchange_object *o = &exchange_objects[i];
        DWORD id = RegistryFindIDByName(o->object);
        if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
            continue;

        PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
        if (!pDataBlock)
            continue;

        PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, o->object);
        if (!pObjectType)
            continue;

        if (o->instances)
            exchange_instances_collect(o->instances, pDataBlock, pObjectType, update_every);
        else
            perflib_charts_collect(
                o->charts,
                o->count,
                "exchange",
                "PerflibExchange",
                pDataBlock,
                pObjectType,
                perflibGetObjectCounter,
                update_every);
    }

    return 0;
}
