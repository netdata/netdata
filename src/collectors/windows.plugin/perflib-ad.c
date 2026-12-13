// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

// DirectoryServices keeps its counters in one instance (NTDS), not at object scope. do_AD() selects it once per
// collection; every counter is read through ad_get_counter(). Only the windows.plugin thread that runs
// do_PerflibAD() touches it.
static PERF_INSTANCE_DEFINITION *ad_instance = NULL;

static bool ad_get_counter(PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType, COUNTER_DATA *cd)
{
    return perflibGetInstanceCounter(pDataBlock, pObjectType, ad_instance, cd);
}

// The NTDS instance, or the sole instance if it has another name; NULL when neither exists.
static PERF_INSTANCE_DEFINITION *ad_find_instance(PERF_DATA_BLOCK *pDataBlock, PERF_OBJECT_TYPE *pObjectType)
{
    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi)
            break;

        char name[64];
        if (getInstanceName(pDataBlock, pObjectType, pi, name, sizeof(name)) && strcasecmp(name, "NTDS") == 0)
            return pi;
    }

    return pObjectType->NumInstances == 1 ? perflibForEachInstance(pDataBlock, pObjectType, NULL) : NULL;
}

// Reads every counter (so each recovers on its own) and sums them; false when any read failed.
static bool ad_sum_counters(
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    COUNTER_DATA *counters,
    size_t count,
    collected_number *sum)
{
    bool ok = true;
    uint64_t total = 0;
    for (size_t i = 0; i < count; i++) {
        if (ad_get_counter(pDataBlock, pObjectType, &counters[i]))
            total += counters[i].current.Data;
        else
            ok = false;
    }

    *sum = (collected_number)total;
    return ok;
}

static bool ad_directory_operations_values(
    struct perflib_chart *chart __maybe_unused,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    collected_number *values)
{
    static COUNTER_DATA reads[] = {
        {.key = "DS % Reads from DRA"},
        {.key = "DS % Reads from KCC"},
        {.key = "DS % Reads from LSA"},
        {.key = "DS % Reads from NSPI"},
        {.key = "DS % Reads from NTDSAPI"},
        {.key = "DS % Reads from SAM"},
        {.key = "DS % Reads Other"},
    };
    static COUNTER_DATA searches[] = {
        {.key = "DS % Searches from DRA"},
        {.key = "DS % Searches from KCC"},
        {.key = "DS % Searches from LSA"},
        {.key = "DS % Searches from NSPI"},
        {.key = "DS % Searches from NTDSAPI"},
        {.key = "DS % Searches from SAM"},
        {.key = "DS % Searches from LDAP"},
        {.key = "DS % Searches Other"},
    };
    static COUNTER_DATA writes[] = {
        {.key = "DS % Writes from DRA"},
        {.key = "DS % Writes from KCC"},
        {.key = "DS % Writes from LSA"},
        {.key = "DS % Writes from NSPI"},
        {.key = "DS % Writes from NTDSAPI"},
        {.key = "DS % Writes from SAM"},
        {.key = "DS % Writes from LDAP"},
        {.key = "DS % Writes Other"},
    };

    // dimensions: read, write, search
    bool reads_ok = ad_sum_counters(pDataBlock, pObjectType, reads, _countof(reads), &values[0]);
    bool searches_ok = ad_sum_counters(pDataBlock, pObjectType, searches, _countof(searches), &values[2]);
    bool writes_ok = ad_sum_counters(pDataBlock, pObjectType, writes, _countof(writes), &values[1]);
    return reads_ok && searches_ok && writes_ok;
}

// "DS Name Cache hit rate" is a fraction: its base (Time) counts lookups, its value (Data) counts hits.
static bool ad_name_cache_is_fraction(const COUNTER_DATA *cd)
{
    return cd->current.CounterType == PERF_RAW_FRACTION || cd->current.CounterType == PERF_LARGE_RAW_FRACTION ||
           cd->current.CounterType == PERF_SAMPLE_FRACTION;
}

static bool ad_name_cache_lookups_values(
    struct perflib_chart *chart,
    PERF_DATA_BLOCK *pDataBlock __maybe_unused,
    PERF_OBJECT_TYPE *pObjectType __maybe_unused,
    collected_number *values)
{
    if (!ad_name_cache_is_fraction(&chart->dims[0].cd))
        return false;

    values[0] = (collected_number)chart->dims[0].cd.current.Time;
    return true;
}

static bool ad_name_cache_hits_values(
    struct perflib_chart *chart,
    PERF_DATA_BLOCK *pDataBlock __maybe_unused,
    PERF_OBJECT_TYPE *pObjectType __maybe_unused,
    collected_number *values)
{
    if (!ad_name_cache_is_fraction(&chart->dims[0].cd))
        return false;

    values[0] = (collected_number)chart->dims[0].cd.current.Data;
    return true;
}

// Windows exposes the 64-bit USN as separate high/low perf counters.
static bool ad_highest_usn(
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    COUNTER_DATA *high,
    COUNTER_DATA *low,
    collected_number *value)
{
    bool high_ok = ad_get_counter(pDataBlock, pObjectType, high);
    bool low_ok = ad_get_counter(pDataBlock, pObjectType, low);
    if (!high_ok || !low_ok)
        return false;

    *value = (collected_number)(((uint64_t)high->current.Data << 32) | (uint64_t)low->current.Data);
    return true;
}

static bool ad_highest_usn_committed_values(
    struct perflib_chart *chart __maybe_unused,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    collected_number *values)
{
    static COUNTER_DATA high = {.key = "DRA Highest USN Committed (High part)"};
    static COUNTER_DATA low = {.key = "DRA Highest USN Committed (Low part)"};
    return ad_highest_usn(pDataBlock, pObjectType, &high, &low, &values[0]);
}

static bool ad_highest_usn_issued_values(
    struct perflib_chart *chart __maybe_unused,
    PERF_DATA_BLOCK *pDataBlock,
    PERF_OBJECT_TYPE *pObjectType,
    collected_number *values)
{
    static COUNTER_DATA high = {.key = "DRA Highest USN Issued (High part)"};
    static COUNTER_DATA low = {.key = "DRA Highest USN Issued (Low part)"};
    return ad_highest_usn(pDataBlock, pObjectType, &high, &low, &values[0]);
}

// Every AD chart, in collection (and creation) order.
static struct perflib_chart ad_charts[] = {
    {
        .id = "address_book_ambiguous_name_resolution",
        .family = "address_book",
        .context = "ad.address_book_ambiguous_name_resolution",
        .title = "Address book ambiguous name resolution",
        .units = "operations/s",
        .priority = PRIO_AD_ADDRESS_BOOK_AMBIGUOUS_NAME_RESOLUTION,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("AB ANR/sec", "ambiguous_name_resolution", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "address_book_browse",
        .family = "address_book",
        .context = "ad.address_book_browse",
        .title = "Address book browse operations",
        .units = "operations/s",
        .priority = PRIO_AD_ADDRESS_BOOK_BROWSE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("AB Browses/sec", "browse", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "address_book_find",
        .family = "address_book",
        .context = "ad.address_book_find",
        .title = "Address book matches",
        .units = "operations/s",
        .priority = PRIO_AD_ADDRESS_BOOK_FIND,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("AB Matches/sec", "find", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "address_book_property_read",
        .family = "address_book",
        .context = "ad.address_book_property_read",
        .title = "Address book property reads",
        .units = "operations/s",
        .priority = PRIO_AD_ADDRESS_BOOK_PROPERTY_READ,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("AB Property Reads/sec", "property_read", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "address_book_search",
        .family = "address_book",
        .context = "ad.address_book_search",
        .title = "Address book searches",
        .units = "operations/s",
        .priority = PRIO_AD_ADDRESS_BOOK_SEARCH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("AB Searches/sec", "search", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "address_book_proxy_search",
        .family = "address_book",
        .context = "ad.address_book_proxy_search",
        .title = "Address book proxy searches",
        .units = "operations/s",
        .priority = PRIO_AD_ADDRESS_BOOK_PROXY_SEARCH,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("AB Proxy Lookups/sec", "proxy_search", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "address_book_client_sessions",
        .family = "address_book",
        .context = "ad.address_book_client_sessions",
        .title = "Address book client sessions",
        .units = "sessions",
        .priority = PRIO_AD_ADDRESS_BOOK_CLIENT_SESSIONS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("AB Client Sessions", "sessions", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "approximate_highest_dnt",
        .family = "database",
        .context = "ad.approximate_highest_dnt",
        .title = "Approximate highest distinguished name tag",
        .units = "dnt",
        .priority = PRIO_AD_APPROXIMATE_HIGHEST_DNT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Approximate highest DNT", "dnt", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "directory_operations_read",
        .family = "database",
        .context = "ad.directory_operations",
        .title = "AD directory operations",
        .units = "operations/s",
        .priority = PRIO_AD_DIROPERATIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        .values = ad_directory_operations_values,
        PERFLIB_DIMS(
            PERFLIB_DIM(NULL, "read", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM(NULL, "write", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM(NULL, "search", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "searches_base",
        .family = "search",
        .context = "ad.searches_base",
        .title = "Directory base searches",
        .units = "searches/s",
        .priority = PRIO_AD_SEARCHES_SCOPE_BASE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Base searches/sec", "base", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "searches_subtree",
        .family = "search",
        .context = "ad.searches_subtree",
        .title = "Directory subtree searches",
        .units = "searches/s",
        .priority = PRIO_AD_SEARCHES_SCOPE_SUBTREE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Subtree searches/sec", "subtree", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "searches_one_level",
        .family = "search",
        .context = "ad.searches_one_level",
        .title = "Directory one-level searches",
        .units = "searches/s",
        .priority = PRIO_AD_SEARCHES_SCOPE_ONE_LEVEL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Onelevel searches/sec", "one_level", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "name_cache_lookups",
        .family = "database",
        .context = "ad.name_cache_lookups",
        .title = "Name cache lookups",
        .units = "lookups/s",
        .priority = PRIO_AD_CACHE_LOOKUP_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        .values = ad_name_cache_lookups_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Name Cache hit rate", "lookups", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "name_cache_hits",
        .family = "database",
        .context = "ad.name_cache_hits",
        .title = "Name cache hits",
        .units = "hits/s",
        .priority = PRIO_AD_CACHE_HITS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        .values = ad_name_cache_hits_values,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Name Cache hit rate", "hits", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "dra_replication_properties_updated",
        .family = "replication",
        .context = "ad.dra_replication_properties_updated",
        .title = "DRA replication properties updated",
        .units = "properties/s",
        .priority = PRIO_AD_REPLICATION_PROPERTY_UPDATED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Inbound Properties Applied/sec", "inbound", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "dra_replication_properties_filtered",
        .family = "replication",
        .context = "ad.dra_replication_properties_filtered",
        .title = "DRA replication properties filtered",
        .units = "properties/s",
        .priority = PRIO_AD_REPLICATION_PROPERTY_FILTERED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Inbound Properties Filtered/sec", "inbound", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "dra_replication_intersite_compressed_traffic",
        .family = "replication",
        .context = "ad.dra_replication_intersite_compressed_traffic",
        .title = "DRA replication compressed traffic between sites",
        .units = "bytes/s",
        .priority = PRIO_AD_REPLICATION_INTERSITE_COMPRESSED,
        .chart_type = RRDSET_TYPE_AREA,
        PERFLIB_DIMS(
            PERFLIB_DIM(
                "DRA Inbound Bytes Compressed (Between Sites, After Compression)/sec",
                "inbound",
                1,
                1,
                RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM(
                "DRA Outbound Bytes Compressed (Between Sites, After Compression)/sec",
                "outbound",
                -1,
                1,
                RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "dra_replication_intrasite_uncompressed_traffic",
        .family = "replication",
        .context = "ad.dra_replication_intrasite_uncompressed_traffic",
        .title = "DRA replication uncompressed traffic within site",
        .units = "bytes/s",
        .priority = PRIO_AD_REPLICATION_INTRASITE_UNCOMPRESSED,
        .chart_type = RRDSET_TYPE_AREA,
        PERFLIB_DIMS(
            PERFLIB_DIM(
                "DRA Inbound Bytes Not Compressed (Within Site)/sec",
                "inbound",
                1,
                1,
                RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM(
                "DRA Outbound Bytes Not Compressed (Within Site)/sec",
                "outbound",
                -1,
                1,
                RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_highest_usn_committed",
        .family = "replication",
        .context = "ad.replication_highest_usn_committed",
        .title = "Highest replication committed update sequence number",
        .units = "usn/s",
        .priority = PRIO_AD_REPLICATION_HIGHEST_USN_COMMITTED,
        .chart_type = RRDSET_TYPE_LINE,
        .values = ad_highest_usn_committed_values,
        PERFLIB_DIMS(
            PERFLIB_DIM(NULL, "committed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_highest_usn_issued",
        .family = "replication",
        .context = "ad.replication_highest_usn_issued",
        .title = "Highest replication issued update sequence number",
        .units = "usn/s",
        .priority = PRIO_AD_REPLICATION_HIGHEST_USN_ISSUED,
        .chart_type = RRDSET_TYPE_LINE,
        .values = ad_highest_usn_issued_values,
        PERFLIB_DIMS(
            PERFLIB_DIM(NULL, "issued", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_inbound_sync_objects_remaining",
        .family = "replication",
        .context = "ad.replication_inbound_sync_objects_remaining",
        .title = "Replication inbound sync objects remaining",
        .units = "objects",
        .priority = PRIO_AD_REPLICATION_INBOUND_SYNC_OBJECTS_REMAINING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Inbound Full Sync Objects Remaining", "remaining", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "replication_inbound_link_value_updates_remaining",
        .family = "replication",
        .context = "ad.replication_inbound_link_value_updates_remaining",
        .title = "Replication inbound link value updates remaining",
        .units = "updates",
        .priority = PRIO_AD_REPLICATION_INBOUND_LINK_VALUE_UPDATES_REMAINING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM(
                "DRA Inbound Link Value Updates Remaining in Packet",
                "remaining",
                1,
                1,
                RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "replication_inbound_objects_updated",
        .family = "replication",
        .context = "ad.replication_inbound_objects_updated",
        .title = "Replication inbound objects updated",
        .units = "objects/s",
        .priority = PRIO_AD_REPLICATION_INBOUND_OBJECTS_UPDATED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Inbound Objects Applied/sec", "updated", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_inbound_objects_filtered",
        .family = "replication",
        .context = "ad.replication_inbound_objects_filtered",
        .title = "Replication inbound objects filtered",
        .units = "objects/s",
        .priority = PRIO_AD_REPLICATION_INBOUND_OBJECTS_FILTERED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Inbound Objects Filtered/sec", "filtered", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "dra_replication_pending_syncs",
        .family = "replication",
        .context = "ad.dra_replication_pending_syncs",
        .title = "DRA replication pending syncs",
        .units = "syncs",
        .priority = PRIO_AD_SYNC_PENDING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Pending Replication Synchronizations", "pending", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "dra_replication_sync_requests",
        .family = "replication",
        .context = "ad.dra_replication_sync_requests",
        .title = "DRA replication sync requests",
        .units = "requests/s",
        .priority = PRIO_AD_SYNC_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Sync Requests Made", "request", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_pending_operations",
        .family = "replication",
        .context = "ad.replication_pending_operations",
        .title = "Replication pending operations",
        .units = "operations",
        .priority = PRIO_AD_REPLICATION_PENDING_OPERATIONS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Pending Replication Operations", "pending", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "replication_sync_requests_success",
        .family = "replication",
        .context = "ad.replication_sync_requests_success",
        .title = "Replication sync requests successful",
        .units = "requests/s",
        .priority = PRIO_AD_SYNC_SUCCESS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Sync Requests Successful", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_sync_requests_schema_mismatch_failure",
        .family = "replication",
        .context = "ad.replication_sync_requests_schema_mismatch_failure",
        .title = "Replication sync requests failed due to schema mismatch",
        .units = "requests/s",
        .priority = PRIO_AD_SYNC_SCHEMA_MISMATCH_FAILURE_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Sync Failures on Schema Mismatch", "failure", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "name_translations_client",
        .family = "directory",
        .context = "ad.name_translations_client",
        .title = "Client name translations",
        .units = "translations/s",
        .priority = PRIO_AD_NAME_TRANSLATIONS_CLIENT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Client Name Translations/sec", "client", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "name_translations_server",
        .family = "directory",
        .context = "ad.name_translations_server",
        .title = "Server name translations",
        .units = "translations/s",
        .priority = PRIO_AD_NAME_TRANSLATIONS_SERVER,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Server Name Translations/sec", "server", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "change_monitors_registered",
        .family = "directory",
        .context = "ad.change_monitors_registered",
        .title = "Registered change monitors",
        .units = "monitors",
        .priority = PRIO_AD_CHANGE_MONITORS_REGISTERED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Monitor List Size", "registered", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "change_monitor_updates_pending",
        .family = "directory",
        .context = "ad.change_monitor_updates_pending",
        .title = "Pending change monitor updates",
        .units = "updates",
        .priority = PRIO_AD_CHANGE_MONITOR_UPDATES_PENDING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Notify Queue Size", "pending", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "directory_search_suboperations",
        .family = "search",
        .context = "ad.directory_search_suboperations",
        .title = "Directory search suboperations",
        .units = "operations/s",
        .priority = PRIO_AD_DIRECTORY_SEARCH_SUBOPERATIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Search sub-operations/sec", "suboperations", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "security_descriptor_propagation_events",
        .family = "directory",
        .context = "ad.security_descriptor_propagation_events",
        .title = "Security descriptor propagation events",
        .units = "events/s",
        .priority = PRIO_AD_SECURITY_DESCRIPTOR_PROPAGATION_EVENTS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Security Descriptor sub-operations/sec", "events", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "security_descriptor_propagation_events_queued",
        .family = "directory",
        .context = "ad.security_descriptor_propagation_events_queued",
        .title = "Security descriptor propagation events queued",
        .units = "events",
        .priority = PRIO_AD_SECURITY_DESCRIPTOR_PROPAGATION_EVENTS_QUEUED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Security Descriptor Propagations Events", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "security_descriptor_propagation_access_wait",
        .family = "directory",
        .context = "ad.security_descriptor_propagation_access_wait",
        .title = "Security descriptor propagation access wait",
        .units = "seconds",
        .priority = PRIO_AD_SECURITY_DESCRIPTOR_PROPAGATION_ACCESS_WAIT_TOTAL_SECONDS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM(
                "DS Security Descriptor Propagator Average Exclusion Time",
                "wait",
                1,
                1,
                RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "security_descriptor_propagation_items_queued",
        .family = "directory",
        .context = "ad.security_descriptor_propagation_items_queued",
        .title = "Security descriptor propagation items queued",
        .units = "items",
        .priority = PRIO_AD_SECURITY_DESCRIPTOR_PROPAGATION_ITEMS_QUEUED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Security Descriptor Propagator Runtime Queue", "queued", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "ds_threads",
        .family = "threads",
        .context = "ad.ds_threads",
        .title = "Directory Service threads",
        .units = "threads",
        .priority = PRIO_AD_THREADS_IN_USE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Threads in Use", "thread", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "ldap_last_bind_time",
        .family = "bind",
        .context = "ad.ldap_last_bind_time",
        .title = "LDAP last successful bind time",
        .units = "seconds",
        .priority = PRIO_AD_BIND_TIME,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Bind Time", "last_bind", 1, 1000, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "binds_digest",
        .family = "bind",
        .context = "ad.binds_digest",
        .title = "Digest binds",
        .units = "binds/s",
        .priority = PRIO_AD_BIND_DIGEST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Digest Binds/sec", "digest", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "binds_ds_client",
        .family = "bind",
        .context = "ad.binds_ds_client",
        .title = "DS client binds",
        .units = "binds/s",
        .priority = PRIO_AD_BIND_DS_CLIENT,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Client Binds/sec", "ds_client", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "binds_ds_server",
        .family = "bind",
        .context = "ad.binds_ds_server",
        .title = "DS server binds",
        .units = "binds/s",
        .priority = PRIO_AD_BIND_DS_SERVER,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Server Binds/sec", "ds_server", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "binds_external",
        .family = "bind",
        .context = "ad.binds_external",
        .title = "External binds",
        .units = "binds/s",
        .priority = PRIO_AD_BIND_EXTERNAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("External Binds/sec", "external", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "binds_fast",
        .family = "bind",
        .context = "ad.binds_fast",
        .title = "Fast binds",
        .units = "binds/s",
        .priority = PRIO_AD_BIND_FAST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Fast Binds/sec", "fast", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "binds_negotiate",
        .family = "bind",
        .context = "ad.binds_negotiate",
        .title = "Negotiated binds",
        .units = "binds/s",
        .priority = PRIO_AD_BIND_NEGOTIATE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Negotiated Binds/sec", "negotiate", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "binds_ntlm",
        .family = "bind",
        .context = "ad.binds_ntlm",
        .title = "NTLM binds",
        .units = "binds/s",
        .priority = PRIO_AD_BIND_NTLM,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("NTLM Binds/sec", "ntlm", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "binds_simple",
        .family = "bind",
        .context = "ad.binds_simple",
        .title = "Simple binds",
        .units = "binds/s",
        .priority = PRIO_AD_BIND_SIMPLE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Simple Binds/sec", "simple", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "binds_ldap",
        .family = "bind",
        .context = "ad.binds_ldap",
        .title = "LDAP successful binds",
        .units = "binds/s",
        .priority = PRIO_AD_BIND_LDAP,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Successful Binds/sec", "ldap", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "ldap_searches",
        .family = "ldap",
        .context = "ad.ldap_searches",
        .title = "LDAP client search operations",
        .units = "searches/s",
        .priority = PRIO_AD_LDAP_SEARCHES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Searches/sec", "searches", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "ldap_closed_connections",
        .family = "ldap",
        .context = "ad.ldap_closed_connections",
        .title = "LDAP closed connections",
        .units = "connections/s",
        .priority = PRIO_AD_LDAP_CLOSED_CONNECTIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Closed Connections/sec", "closed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "ldap_opened_connections_ldap",
        .family = "ldap",
        .context = "ad.ldap_opened_connections_ldap",
        .title = "LDAP opened connections",
        .units = "connections/s",
        .priority = PRIO_AD_LDAP_OPENED_CONNECTIONS_LDAP,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP New Connections/sec", "ldap", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "ldap_opened_connections_ldaps",
        .family = "ldap",
        .context = "ad.ldap_opened_connections_ldaps",
        .title = "LDAPS opened connections",
        .units = "connections/s",
        .priority = PRIO_AD_LDAP_OPENED_CONNECTIONS_LDAPS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP New SSL Connections/sec", "ldaps", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "ldap_active_threads",
        .family = "threads",
        .context = "ad.ldap_active_threads",
        .title = "LDAP active threads",
        .units = "threads",
        .priority = PRIO_AD_LDAP_ACTIVE_THREADS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Active Threads", "active", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "ldap_udp_operations",
        .family = "ldap",
        .context = "ad.ldap_udp_operations",
        .title = "LDAP UDP operations",
        .units = "operations/s",
        .priority = PRIO_AD_LDAP_UDP_OPERATIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP UDP operations/sec", "udp", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "ldap_writes",
        .family = "ldap",
        .context = "ad.ldap_writes",
        .title = "LDAP writes",
        .units = "writes/s",
        .priority = PRIO_AD_LDAP_WRITES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Writes/sec", "writes", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "ldap_client_sessions",
        .family = "ldap",
        .context = "ad.ldap_client_sessions",
        .title = "LDAP client sessions",
        .units = "sessions",
        .priority = PRIO_AD_LDAP_CLIENT_SESSIONS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("LDAP Client Sessions", "sessions", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "link_values_cleaned",
        .family = "cleanup",
        .context = "ad.link_values_cleaned",
        .title = "Link values cleaned",
        .units = "values/s",
        .priority = PRIO_AD_LINK_VALUES_CLEANED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Link Values Cleaned/sec", "cleaned", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "phantom_objects_cleaned",
        .family = "cleanup",
        .context = "ad.phantom_objects_cleaned",
        .title = "Phantom objects cleaned",
        .units = "objects/s",
        .priority = PRIO_AD_PHANTOM_OBJECTS_CLEANED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Phantoms Cleaned/sec", "cleaned", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "phantom_objects_visited",
        .family = "cleanup",
        .context = "ad.phantom_objects_visited",
        .title = "Phantom objects visited",
        .units = "objects/s",
        .priority = PRIO_AD_PHANTOM_OBJECTS_VISITED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Phantoms Visited/sec", "visited", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "tombstoned_objects_collected",
        .family = "cleanup",
        .context = "ad.tombstoned_objects_collected",
        .title = "Tombstoned objects collected",
        .units = "objects/s",
        .priority = PRIO_AD_TOMBSTONED_OBJECTS_COLLECTED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Tombstones Garbage Collected/sec", "collected", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "tombstoned_objects_visited",
        .family = "cleanup",
        .context = "ad.tombstoned_objects_visited",
        .title = "Tombstoned objects visited",
        .units = "objects/s",
        .priority = PRIO_AD_TOMBSTONED_OBJECTS_VISITED_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Tombstones Visited/sec", "visited", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_group_membership_evaluations",
        .family = "sam",
        .context = "ad.sam_group_membership_evaluations",
        .title = "SAM group membership evaluations",
        .units = "evaluations/s",
        .priority = PRIO_AD_SAM_GROUP_MEMBERSHIP_EVALUATIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM Global Group Membership Evaluations/sec", "global", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM(
                "SAM Domain Local Group Membership Evaluations/sec",
                "domain_local",
                1,
                1,
                RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM(
                "SAM Universal Group Membership Evaluations/sec",
                "universal",
                1,
                1,
                RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_group_membership_global_catalog_evaluations",
        .family = "sam",
        .context = "ad.sam_group_membership_global_catalog_evaluations",
        .title = "SAM group membership global catalog evaluations",
        .units = "evaluations/s",
        .priority = PRIO_AD_SAM_GROUP_MEMBERSHIP_GLOBAL_CATALOG_EVALUATIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM GC Evaluations/sec", "global_catalog", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_group_membership_evaluations_nontransitive",
        .family = "sam",
        .context = "ad.sam_group_membership_evaluations_nontransitive",
        .title = "SAM non-transitive membership evaluations",
        .units = "evaluations/s",
        .priority = PRIO_AD_SAM_GROUP_MEMBERSHIP_EVALUATIONS_NONTRANSITIVE_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM(
                "SAM Non-Transitive Membership Evaluations/sec",
                "nontransitive",
                1,
                1,
                RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_group_membership_evaluations_transitive",
        .family = "sam",
        .context = "ad.sam_group_membership_evaluations_transitive",
        .title = "SAM transitive membership evaluations",
        .units = "evaluations/s",
        .priority = PRIO_AD_SAM_GROUP_MEMBERSHIP_EVALUATIONS_TRANSITIVE_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM Transitive Membership Evaluations/sec", "transitive", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_group_evaluation_latency",
        .family = "sam",
        .context = "ad.sam_group_evaluation_latency",
        .title = "SAM group evaluation latency",
        .units = "latency",
        .priority = PRIO_AD_SAM_GROUP_EVALUATION_LATENCY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM Account Group Evaluation Latency", "account_group", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("SAM Resource Group Evaluation Latency", "resource_group", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "sam_computer_creation_requests",
        .family = "sam",
        .context = "ad.sam_computer_creation_requests",
        .title = "SAM computer creation requests",
        .units = "requests/s",
        .priority = PRIO_AD_SAM_COMPUTER_CREATION_REQUESTS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM Machine Creation Attempts/sec", "request", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_computer_creation_successful_requests",
        .family = "sam",
        .context = "ad.sam_computer_creation_successful_requests",
        .title = "SAM successful computer creation requests",
        .units = "requests/s",
        .priority = PRIO_AD_SAM_COMPUTER_CREATION_SUCCESSFUL_REQUESTS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM(
                "SAM Successful Computer Creations/sec: Includes all requests",
                "success",
                1,
                1,
                RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_user_creation_requests",
        .family = "sam",
        .context = "ad.sam_user_creation_requests",
        .title = "SAM user creation requests",
        .units = "requests/s",
        .priority = PRIO_AD_SAM_USER_CREATION_REQUESTS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM User Creation Attempts/sec", "request", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_user_creation_successful_requests",
        .family = "sam",
        .context = "ad.sam_user_creation_successful_requests",
        .title = "SAM successful user creation requests",
        .units = "requests/s",
        .priority = PRIO_AD_SAM_USER_CREATION_SUCCESSFUL_REQUESTS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM Successful User Creations/sec", "success", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_query_display_requests",
        .family = "sam",
        .context = "ad.sam_query_display_requests",
        .title = "SAM query display requests",
        .units = "requests/s",
        .priority = PRIO_AD_SAM_QUERY_DISPLAY_REQUESTS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM Display Information Queries/sec", "query", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_enumerations",
        .family = "sam",
        .context = "ad.sam_enumerations",
        .title = "SAM enumerations",
        .units = "enumerations/s",
        .priority = PRIO_AD_SAM_ENUMERATIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM Enumerations/sec", "enumeration", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_membership_changes",
        .family = "sam",
        .context = "ad.sam_membership_changes",
        .title = "SAM membership changes",
        .units = "changes/s",
        .priority = PRIO_AD_SAM_MEMBERSHIP_CHANGES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM Membership Changes/sec", "change", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "sam_password_changes",
        .family = "sam",
        .context = "ad.sam_password_changes",
        .title = "SAM password changes",
        .units = "changes/s",
        .priority = PRIO_AD_SAM_PASSWORD_CHANGES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("SAM Password Changes/sec", "change", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "atq_outstanding_requests",
        .family = "queue",
        .context = "ad.atq_outstanding_requests",
        .title = "Outstanding requests",
        .units = "requests",
        .priority = PRIO_AD_OUTSTANDING_REQUEST,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("ATQ Outstanding Queued Requests", "outstanding", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "atq_estimated_delay",
        .family = "queue",
        .context = "ad.atq_estimated_delay",
        .title = "Estimated queue delay",
        .units = "seconds",
        .priority = PRIO_AD_ATQ_ESTIMATED_DELAY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("ATQ Estimated Queue Delay", "delay", 1, 1000, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "atq_average_request_latency",
        .family = "queue",
        .context = "ad.atq_average_request_latency",
        .title = "Average request processing time",
        .units = "seconds",
        .priority = PRIO_AD_AVG_REQUEST_LATENCY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("ATQ Request Latency", "time", 1, 1000, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "atq_current_threads_ldap",
        .family = "threads",
        .context = "ad.atq_current_threads_ldap",
        .title = "Current ATQ LDAP threads",
        .units = "threads",
        .priority = PRIO_AD_ATQ_CURRENT_THREADS_LDAP,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("ATQ Threads LDAP", "ldap", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "atq_current_threads_other",
        .family = "threads",
        .context = "ad.atq_current_threads_other",
        .title = "Current ATQ other threads",
        .units = "threads",
        .priority = PRIO_AD_ATQ_CURRENT_THREADS_OTHER,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("ATQ Threads Other", "other", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "atq_current_threads_total",
        .family = "threads",
        .context = "ad.atq_current_threads_total",
        .title = "Current ATQ total threads",
        .units = "threads",
        .priority = PRIO_AD_ATQ_CURRENT_THREADS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("ATQ Threads Total", "total", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "database_operations",
        .family = "database",
        .context = "ad.database_operations",
        .title = "AD database operations",
        .units = "operations/s",
        .priority = PRIO_AD_OPERATIONS_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Database adds/sec", "add", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Database deletes/sec", "delete", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Database modifys/sec", "modify", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Database recycles/sec", "recycle", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "directory_reads",
        .family = "directory",
        .context = "ad.directory_reads",
        .title = "Directory reads",
        .units = "reads/s",
        .priority = PRIO_AD_DIRECTORY_READS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Directory Reads/sec", "read", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "directory_searches",
        .family = "directory",
        .context = "ad.directory_searches",
        .title = "Directory searches",
        .units = "searches/s",
        .priority = PRIO_AD_DIRECTORY_SEARCHES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Directory Searches/sec", "search", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "directory_writes",
        .family = "directory",
        .context = "ad.directory_writes",
        .title = "Directory writes",
        .units = "writes/s",
        .priority = PRIO_AD_DIRECTORY_WRITES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DS Directory Writes/sec", "write", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_inbound_object_updates_remaining",
        .family = "replication",
        .context = "ad.replication_inbound_object_updates_remaining",
        .title = "Replication inbound object updates remaining",
        .units = "updates",
        .priority = PRIO_AD_REPLICATION_INBOUND_OBJECT_UPDATES_REMAINING,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Inbound Object Updates Remaining in Packet", "remaining", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "replication_inbound_values_dns_only",
        .family = "replication",
        .context = "ad.replication_inbound_values_dns_only",
        .title = "DRA replication inbound values DNs only",
        .units = "values/s",
        .priority = PRIO_AD_REPLICATION_INBOUND_VALUES_DNS_ONLY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Inbound Values (DNs only)/sec", "dns_only", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_inbound_values_total",
        .family = "replication",
        .context = "ad.replication_inbound_values_total",
        .title = "DRA replication inbound values total",
        .units = "values/s",
        .priority = PRIO_AD_REPLICATION_INBOUND_VALUES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Inbound Values Total/sec", "total", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_outbound_objects_filtered",
        .family = "replication",
        .context = "ad.replication_outbound_objects_filtered",
        .title = "Replication outbound objects filtered",
        .units = "objects/s",
        .priority = PRIO_AD_REPLICATION_OUTBOUND_OBJECTS_FILTERED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Outbound Objects Filtered/sec", "filtered", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_outbound_objects",
        .family = "replication",
        .context = "ad.replication_outbound_objects",
        .title = "Replication outbound objects",
        .units = "objects/s",
        .priority = PRIO_AD_REPLICATION_OUTBOUND_OBJECTS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Outbound Objects/sec", "objects", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_outbound_properties",
        .family = "replication",
        .context = "ad.replication_outbound_properties",
        .title = "Replication outbound properties",
        .units = "properties/s",
        .priority = PRIO_AD_REPLICATION_OUTBOUND_PROPERTIES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Outbound Properties/sec", "properties", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_outbound_values_dns_only",
        .family = "replication",
        .context = "ad.replication_outbound_values_dns_only",
        .title = "DRA replication outbound values DNs only",
        .units = "values/s",
        .priority = PRIO_AD_REPLICATION_OUTBOUND_VALUES_DNS_ONLY,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Outbound Values (DNs only)/sec", "dns_only", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_outbound_values_total",
        .family = "replication",
        .context = "ad.replication_outbound_values_total",
        .title = "DRA replication outbound values total",
        .units = "values/s",
        .priority = PRIO_AD_REPLICATION_OUTBOUND_VALUES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Outbound Values Total/sec", "total", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_threads_getting_nc_changes",
        .family = "replication",
        .context = "ad.replication_threads_getting_nc_changes",
        .title = "DRA threads getting NC changes",
        .units = "threads",
        .priority = PRIO_AD_REPLICATION_THREADS_GETTING_NC_CHANGES,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Threads Getting NC Changes", "threads", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "replication_threads_getting_nc_changes_holding_semaphore",
        .family = "replication",
        .context = "ad.replication_threads_getting_nc_changes_holding_semaphore",
        .title = "DRA threads getting NC changes holding semaphore",
        .units = "threads",
        .priority = PRIO_AD_REPLICATION_THREADS_GETTING_NC_CHANGES_HOLDING_SEMAPHORE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Threads Getting NC Changes Holding Semaphore", "threads", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "transitive_operations",
        .family = "database",
        .context = "ad.transitive_operations",
        .title = "Transitive operations",
        .units = "operations/s",
        .priority = PRIO_AD_TRANSITIVE_OPERATIONS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Transitive operations/sec", "operations", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "transitive_suboperations",
        .family = "database",
        .context = "ad.transitive_suboperations",
        .title = "Transitive suboperations",
        .units = "suboperations/s",
        .priority = PRIO_AD_TRANSITIVE_SUBOPERATIONS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Transitive suboperations/sec", "suboperations", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_inbound_bytes_total",
        .family = "replication",
        .context = "ad.replication_inbound_bytes_total",
        .title = "DRA replication inbound bytes total",
        .units = "bytes/s",
        .priority = PRIO_AD_REPLICATION_INBOUND_BYTES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Inbound Bytes Total/sec", "inbound", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "replication_outbound_bytes_total",
        .family = "replication",
        .context = "ad.replication_outbound_bytes_total",
        .title = "DRA replication outbound bytes total",
        .units = "bytes/s",
        .priority = PRIO_AD_REPLICATION_OUTBOUND_BYTES_TOTAL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("DRA Outbound Bytes Total/sec", "outbound", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static bool do_AD(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "DirectoryServices");
    if (!pObjectType)
        return false;

    ad_instance = ad_find_instance(pDataBlock, pObjectType);
    if (!ad_instance)
        return false;

    perflib_charts_collect(
        ad_charts, _countof(ad_charts), "ad", "PerflibAD", pDataBlock, pObjectType, ad_get_counter, update_every);

    return true;
}

int do_PerflibAD(int update_every, usec_t dt __maybe_unused)
{
    DWORD id = RegistryFindIDByName("DirectoryServices");
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    if (!do_AD(pDataBlock, update_every))
        return 0;

    return 0;
}
