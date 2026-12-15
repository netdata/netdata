// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

// DNS publishes event counts as PERF_COUNTER_RAWCOUNT running totals, and only some have a "/sec" twin, so rates are
// derived incrementally from the raw value; counter types also carry a running total. Gauges take only raw counts.
// A counter of another type counts as not read: its dimension gets a gap.
static bool dns_read_rate(PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType, COUNTER_DATA *cd)
{
    if (!perflibGetObjectCounter(pDataBlock, pObjectType, cd))
        return false;

    DWORD type = cd->current.CounterType;
    return type == PERF_COUNTER_RAWCOUNT || type == PERF_COUNTER_LARGE_RAWCOUNT || type == PERF_COUNTER_COUNTER ||
           type == PERF_COUNTER_BULK_COUNT;
}

static bool dns_read_gauge(PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType, COUNTER_DATA *cd)
{
    if (!perflibGetObjectCounter(pDataBlock, pObjectType, cd))
        return false;

    DWORD type = cd->current.CounterType;
    return type == PERF_COUNTER_RAWCOUNT || type == PERF_COUNTER_LARGE_RAWCOUNT;
}

#define DNS_RATE(counter_key, dim_id, dim_name)                                                                       \
    PERFLIB_DIM_NAMED(counter_key, dim_id, dim_name, 1, 1, RRD_ALGORITHM_INCREMENTAL)
#define DNS_GAUGE(counter_key, dim_id, dim_name)                                                                      \
    PERFLIB_DIM_NAMED(counter_key, dim_id, dim_name, 1, 1, RRD_ALGORITHM_ABSOLUTE)

static struct perflib_chart dns_rate_charts[] = {
    {
        .id = "queries",
        .family = "dns",
        .context = "windows.dns.queries",
        .title = "DNS queries received",
        .units = "queries/s",
        .priority = PRIO_DNS_QUERIES,
        .chart_type = RRDSET_TYPE_STACKED,
        PERFLIB_DIMS(
            DNS_RATE("TCP Query Received", "tcp", "TCP"),
            DNS_RATE("UDP Query Received", "udp", "UDP")),
    },
    {
        .id = "responses",
        .family = "dns",
        .context = "windows.dns.responses",
        .title = "DNS responses sent",
        .units = "responses/s",
        .priority = PRIO_DNS_RESPONSES,
        .chart_type = RRDSET_TYPE_STACKED,
        PERFLIB_DIMS(
            DNS_RATE("TCP Response Sent", "tcp", "TCP"),
            DNS_RATE("UDP Response Sent", "udp", "UDP")),
    },
    {
        .id = "query_handling",
        .family = "dns",
        .context = "windows.dns.query_handling",
        .title = "DNS queries dropped",
        .units = "queries/s",
        .priority = PRIO_DNS_QUERY_HANDLING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("Query Dropped Total", "dropped_total", "Dropped total"),
            DNS_RATE("Query Dropped By Policy", "dropped_policy", "Dropped by policy"),
            DNS_RATE("Query Dropped By Response Rate Limiting", "dropped_rate_limiting", "Dropped by rate limiting"),
            DNS_RATE("Query Dropped Send", "dropped_send", "Dropped on send"),
            DNS_RATE("Query Dropped Bad Socket", "dropped_bad_socket", "Dropped on bad socket")),
    },
    {
        .id = "suppressed_responses",
        .family = "dns",
        .context = "windows.dns.suppressed_responses",
        .title = "DNS responses suppressed",
        .units = "responses/s",
        .priority = PRIO_DNS_SUPPRESSED_RESPONSES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("Responses Suppressed", "suppressed", "Suppressed")),
    },
    {
        .id = "recursive_queries",
        .family = "dns",
        .context = "windows.dns.recursive_queries",
        .title = "DNS recursive queries",
        .units = "queries/s",
        .priority = PRIO_DNS_RECURSIVE_QUERIES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("Recursive Queries", "queries", "Queries"),
            DNS_RATE("Recursive Query Failure", "failures", "Failures")),
    },
    {
        .id = "recursive_send_timeouts",
        .family = "dns",
        .context = "windows.dns.recursive_send_timeouts",
        .title = "DNS recursive send timeouts",
        .units = "timeouts/s",
        .priority = PRIO_DNS_RECURSIVE_SEND_TIMEOUTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("Recursive Send TimeOuts", "timeouts", "Timeouts")),
    },
    {
        .id = "zone_transfer_requests_received",
        .family = "dns",
        .context = "windows.dns.zone_transfer_requests_received",
        .title = "DNS zone transfer requests received",
        .units = "requests/s",
        .priority = PRIO_DNS_ZONE_REQUESTS_RECEIVED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("AXFR Request Received", "axfr", "AXFR"),
            DNS_RATE("IXFR Request Received", "ixfr", "IXFR")),
    },
    {
        .id = "zone_transfer_requests_sent",
        .family = "dns",
        .context = "windows.dns.zone_transfer_requests_sent",
        .title = "DNS zone transfer requests sent",
        .units = "requests/s",
        .priority = PRIO_DNS_ZONE_REQUESTS_SENT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("AXFR Request Sent", "axfr", "AXFR"),
            DNS_RATE("IXFR Request Sent", "ixfr", "IXFR"),
            DNS_RATE("Zone Transfer SOA Request Sent", "soa", "SOA")),
    },
    {
        .id = "zone_transfer_responses_received",
        .family = "dns",
        .context = "windows.dns.zone_transfer_responses_received",
        .title = "DNS zone transfer responses received",
        .units = "responses/s",
        .priority = PRIO_DNS_ZONE_RESPONSES_RECEIVED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("AXFR Response Received", "axfr", "AXFR"),
            DNS_RATE("IXFR Response Received", "ixfr", "IXFR")),
    },
    {
        .id = "zone_transfer_success_received",
        .family = "dns",
        .context = "windows.dns.zone_transfer_success_received",
        .title = "DNS zone transfers completed on secondary",
        .units = "transfers/s",
        .priority = PRIO_DNS_ZONE_SUCCESS_RECEIVED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("AXFR Success Received", "axfr", "AXFR"),
            DNS_RATE("IXFR TCP Success Received", "ixfr_tcp", "IXFR over TCP"),
            DNS_RATE("IXFR UDP Success Received", "ixfr_udp", "IXFR over UDP")),
    },
    {
        .id = "zone_transfer_success_sent",
        .family = "dns",
        .context = "windows.dns.zone_transfer_success_sent",
        .title = "DNS zone transfers completed on primary",
        .units = "transfers/s",
        .priority = PRIO_DNS_ZONE_SUCCESS_SENT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("AXFR Success Sent", "axfr", "AXFR"),
            DNS_RATE("IXFR Success Sent", "ixfr", "IXFR")),
    },
    {
        .id = "zone_transfer_failures",
        .family = "dns",
        .context = "windows.dns.zone_transfer_failures",
        .title = "DNS zone transfer failures",
        .units = "failures/s",
        .priority = PRIO_DNS_ZONE_FAILURES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("Zone Transfer Failure", "failures", "Failures")),
    },
    {
        .id = "notify_received",
        .family = "dns",
        .context = "windows.dns.notify_received",
        .title = "DNS notifications received",
        .units = "notifications/s",
        .priority = PRIO_DNS_NOTIFY_RECEIVED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("Notify Received", "received", "Received")),
    },
    {
        .id = "notify_sent",
        .family = "dns",
        .context = "windows.dns.notify_sent",
        .title = "DNS notifications sent",
        .units = "notifications/s",
        .priority = PRIO_DNS_NOTIFY_SENT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("Notify Sent", "sent", "Sent")),
    },
    {
        .id = "dynamic_updates",
        .family = "dns",
        .context = "windows.dns.dynamic_updates",
        .title = "DNS dynamic update events",
        .units = "updates/s",
        .priority = PRIO_DNS_DYNAMIC_UPDATES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("Dynamic Update NoOperation", "no_operation", "No operation"),
            DNS_RATE("Dynamic Update Written to Database", "written", "Written to database"),
            DNS_RATE("Dynamic Update Rejected", "rejected", "Rejected"),
            DNS_RATE("Dynamic Update TimeOuts", "timed_out", "Timed out"),
            DNS_RATE("Secure Update Received", "secure_received", "Secure update received"),
            DNS_RATE("Secure Update Failure", "secure_failure", "Secure update failures")),
    },
    {
        .id = "unmatched_responses",
        .family = "dns",
        .context = "windows.dns.unmatched_responses",
        .title = "DNS unmatched responses",
        .units = "responses/s",
        .priority = PRIO_DNS_UNMATCHED_RESPONSES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("Unmatched Responses Received", "unmatched", "Unmatched")),
    },
    {
        .id = "wins_lookups",
        .family = "dns",
        .context = "windows.dns.wins_lookups",
        .title = "DNS WINS lookups received",
        .units = "lookups/s",
        .priority = PRIO_DNS_WINS_LOOKUPS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("WINS Lookup Received", "forward", "Forward"),
            DNS_RATE("WINS Reverse Lookup Received", "reverse", "Reverse")),
    },
    {
        .id = "wins_responses",
        .family = "dns",
        .context = "windows.dns.wins_responses",
        .title = "DNS WINS responses sent",
        .units = "responses/s",
        .priority = PRIO_DNS_WINS_RESPONSES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_RATE("WINS Response Sent", "forward", "Forward"),
            DNS_RATE("WINS Reverse Response Sent", "reverse", "Reverse")),
    },
};

static struct perflib_chart dns_gauge_charts[] = {
    {
        .id = "remote_queries",
        .family = "dns",
        .context = "windows.dns.remote_queries",
        .title = "DNS remote queries in flight",
        .units = "queries",
        .priority = PRIO_DNS_REMOTE_QUERIES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_GAUGE("Total Remote Inflight Queries", "in_flight", "In flight")),
    },
    {
        .id = "dynamic_updates_queued",
        .family = "dns",
        .context = "windows.dns.dynamic_updates_queued",
        .title = "DNS dynamic updates queued",
        .units = "updates",
        .priority = PRIO_DNS_DYNAMIC_UPDATES_QUEUED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_GAUGE("Dynamic Update Queued", "queued", "Queued")),
    },
    {
        .id = "memory_used",
        .family = "dns",
        .context = "windows.dns.memory_used",
        .title = "DNS server memory used",
        .units = "bytes",
        .priority = PRIO_DNS_MEMORY_USED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            DNS_GAUGE("Caching Memory", "caching", "Caching"),
            DNS_GAUGE("Database Node Memory", "database_node", "Database node"),
            DNS_GAUGE("Nbstat Memory", "nbstat", "NetBIOS statistics"),
            DNS_GAUGE("Record Flow Memory", "record_flow", "Record flow"),
            DNS_GAUGE("TCP Message Memory", "tcp_message", "TCP message"),
            DNS_GAUGE("UDP Message Memory", "udp_message", "UDP message")),
    },
};

#undef DNS_RATE
#undef DNS_GAUGE

int do_PerflibDNS(int update_every, usec_t dt __maybe_unused)
{
    DWORD id = RegistryFindIDByName("DNS");
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return 0;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "DNS");
    if (!pObjectType)
        return 0;

    perflib_charts_collect(
        dns_rate_charts,
        _countof(dns_rate_charts),
        "dns_server",
        "PerflibDNS",
        pDataBlock,
        pObjectType,
        dns_read_rate,
        update_every);
    perflib_charts_collect(
        dns_gauge_charts,
        _countof(dns_gauge_charts),
        "dns_server",
        "PerflibDNS",
        pDataBlock,
        pObjectType,
        dns_read_gauge,
        update_every);
    return 0;
}
