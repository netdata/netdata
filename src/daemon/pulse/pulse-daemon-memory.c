// SPDX-License-Identifier: GPL-3.0-or-later

#define PULSE_INTERNALS 1
#include "pulse-daemon-memory.h"
#include "streaming/stream-replication-sender.h"
#include "health/health.h"
#include "web/api/queries/query-memory-budget.h"

static size_t rrd_slot_memory = 0;

void rrd_slot_memory_added(size_t added) {
    __atomic_add_fetch(&rrd_slot_memory, added, __ATOMIC_RELAXED);
}

void rrd_slot_memory_removed(size_t added) {
    __atomic_sub_fetch(&rrd_slot_memory, added, __ATOMIC_RELAXED);
}

#define dictionary_stats_memory_total(stats) \
    ((stats).memory.dict + (stats).memory.values + (stats).memory.index)

struct netdata_buffers_statistics netdata_buffers_statistics = { 0 };

// The buffers netdata.memory "buffers" sums and netdata.memory_buffers breaks down,
// in the order of the netdata.memory_buffers dimensions.
enum pulse_buffers {
    PULSE_BUFFERS_QUERIES = 0,
    PULSE_BUFFERS_COLLECTION,
    PULSE_BUFFERS_ACLK,
    PULSE_BUFFERS_API,
    PULSE_BUFFERS_FUNCTIONS,
    PULSE_BUFFERS_SQLITE,
    PULSE_BUFFERS_EXPORTERS,
    PULSE_BUFFERS_HEALTH,
    PULSE_BUFFERS_STREAMING,
    PULSE_BUFFERS_STREAMING_CBUF,
    PULSE_BUFFERS_REPLICATION,
    PULSE_BUFFERS_WEB,
    PULSE_BUFFERS_ARAL_BY_SIZE_FREE,
    PULSE_BUFFERS_ARAL_JUDY_FREE,
    PULSE_BUFFERS_UUID,

    // terminator
    PULSE_BUFFERS_MAX,
};

static const char *pulse_buffers_dimension[PULSE_BUFFERS_MAX] = {
    [PULSE_BUFFERS_QUERIES] = "queries",
    [PULSE_BUFFERS_COLLECTION] = "collection",
    [PULSE_BUFFERS_ACLK] = "aclk",
    [PULSE_BUFFERS_API] = "api",
    [PULSE_BUFFERS_FUNCTIONS] = "functions",
    [PULSE_BUFFERS_SQLITE] = "sqlite",
    [PULSE_BUFFERS_EXPORTERS] = "exporters",
    [PULSE_BUFFERS_HEALTH] = "health",
    [PULSE_BUFFERS_STREAMING] = "streaming",
    [PULSE_BUFFERS_STREAMING_CBUF] = "streaming cbuf",
    [PULSE_BUFFERS_REPLICATION] = "replication",
    [PULSE_BUFFERS_WEB] = "web",
    [PULSE_BUFFERS_ARAL_BY_SIZE_FREE] = "aral-by-size free",
    [PULSE_BUFFERS_ARAL_JUDY_FREE] = "aral-judy free",
    [PULSE_BUFFERS_UUID] = "uuid",
};

// read every buffer once and return their total
static size_t pulse_buffers_get(size_t buffers[PULSE_BUFFERS_MAX]) {
    buffers[PULSE_BUFFERS_QUERIES] = netdata_buffers_statistics.query_targets_size + onewayalloc_allocated_memory();
    buffers[PULSE_BUFFERS_COLLECTION] = netdata_buffers_statistics.rrdset_done_rda_size;
    buffers[PULSE_BUFFERS_ACLK] = netdata_buffers_statistics.buffers_aclk;
    buffers[PULSE_BUFFERS_API] = netdata_buffers_statistics.buffers_api;
    buffers[PULSE_BUFFERS_FUNCTIONS] = nrpc_buffers_functions;
    buffers[PULSE_BUFFERS_SQLITE] = netdata_buffers_statistics.buffers_sqlite;
    buffers[PULSE_BUFFERS_EXPORTERS] = netdata_buffers_statistics.buffers_exporters;
    buffers[PULSE_BUFFERS_HEALTH] = netdata_buffers_statistics.buffers_health;
    buffers[PULSE_BUFFERS_STREAMING] = netdata_buffers_statistics.buffers_streaming;
    buffers[PULSE_BUFFERS_STREAMING_CBUF] = netdata_buffers_statistics.cbuffers_streaming;
    buffers[PULSE_BUFFERS_REPLICATION] = replication_sender_allocated_buffers();
    buffers[PULSE_BUFFERS_WEB] = netdata_buffers_statistics.buffers_web;
    buffers[PULSE_BUFFERS_ARAL_BY_SIZE_FREE] = aral_by_size_free_bytes();
    buffers[PULSE_BUFFERS_ARAL_JUDY_FREE] = judy_aral_free_bytes();
    buffers[PULSE_BUFFERS_UUID] = uuidmap_free_bytes();

    size_t total = 0;
    for(size_t i = 0; i < PULSE_BUFFERS_MAX; i++)
        total += buffers[i];

    return total;
}

void pulse_daemon_memory_do(bool extended __maybe_unused) {
    size_t buffers[PULSE_BUFFERS_MAX];
    size_t buffers_total = pulse_buffers_get(buffers);

    {
        static RRDSET *st_memory = NULL;
        static RRDDIM *rd_db_dbengine = NULL;
        static RRDDIM *rd_db_rrd = NULL;
        static RRDDIM *rd_db_sqlite3 = NULL;

#ifdef DICT_WITH_STATS
        static RRDDIM *rd_collectors = NULL;
        static RRDDIM *rd_rrdhosts = NULL;
        static RRDDIM *rd_rrdsets = NULL;
        static RRDDIM *rd_rrddims = NULL;
        static RRDDIM *rd_contexts = NULL;
        static RRDDIM *rd_health = NULL;
        static RRDDIM *rd_functions = NULL;
        static RRDDIM *rd_replication = NULL;
#else
        static RRDDIM *rd_metadata = NULL;
#endif
        static RRDDIM *rd_uuid = NULL;
        static RRDDIM *rd_labels = NULL; // labels use dictionary like statistics, but it is not ARAL based dictionary
        static RRDDIM *rd_ml = NULL;
        static RRDDIM *rd_strings = NULL;
        static RRDDIM *rd_streaming = NULL;
        static RRDDIM *rd_buffers = NULL;
        static RRDDIM *rd_workers = NULL;
        static RRDDIM *rd_aral = NULL;
        static RRDDIM *rd_judy = NULL;
        static RRDDIM *rd_slots = NULL;
        static RRDDIM *rd_health_log = NULL;
        static RRDDIM *rd_other = NULL;

        if (unlikely(!st_memory)) {
            st_memory = rrdset_create_localhost(
                "netdata",
                "memory",
                NULL,
                "Memory Usage",
                NULL,
                "Netdata Memory",
                "bytes",
                "netdata",
                "pulse",
                130100,
                pulse_update_every(),
                RRDSET_TYPE_STACKED);

            rd_db_dbengine = rrddim_add(st_memory, "dbengine", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_db_rrd = rrddim_add(st_memory, "rrd", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_db_sqlite3 = rrddim_add(st_memory, "sqlite3", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

#ifdef DICT_WITH_STATS
            rd_collectors = rrddim_add(st_memory, "collectors", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_rrdhosts = rrddim_add(st_memory, "hosts", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_rrdsets = rrddim_add(st_memory, "rrdset", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_rrddims = rrddim_add(st_memory, "rrddim", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_contexts = rrddim_add(st_memory, "contexts", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_health = rrddim_add(st_memory, "health", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_functions = rrddim_add(st_memory, "functions", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_replication = rrddim_add(st_memory, "replication", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
#else
            rd_metadata = rrddim_add(st_memory, "metadata", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
#endif
            rd_uuid = rrddim_add(st_memory, "uuid", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_labels = rrddim_add(st_memory, "labels", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_ml = rrddim_add(st_memory, "ML", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_strings = rrddim_add(st_memory, "strings", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_streaming = rrddim_add(st_memory, "streaming", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_buffers = rrddim_add(st_memory, "buffers", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_workers = rrddim_add(st_memory, "workers", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_aral = rrddim_add(st_memory, "aral", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_judy = rrddim_add(st_memory, "judy", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_slots = rrddim_add(st_memory, "slots", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_other = rrddim_add(st_memory, "other", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            rd_health_log = rrddim_add(st_memory, "health log", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        sqlite3_int64 sqlite3_memory_used_current = 0, sqlite3_memory_used_highwater = 0;
        sqlite3_status64(SQLITE_STATUS_MEMORY_USED, &sqlite3_memory_used_current, &sqlite3_memory_used_highwater, 1);

        size_t strings_memory = 0, strings_index = 0;
        string_statistics(NULL, NULL, NULL, NULL, NULL, &strings_memory, &strings_index, NULL, NULL);
        
        size_t health_log_memory = aral_used_bytes_from_stats(health_alarm_entry_aral_stats());

        rrddim_set_by_pointer(st_memory, rd_db_dbengine, (collected_number)pulse_dbengine_total_memory);
        rrddim_set_by_pointer(
            st_memory, rd_db_rrd,
            (collected_number)__atomic_load_n(&pulse_rrd_memory_size, __ATOMIC_RELAXED));
        rrddim_set_by_pointer(st_memory, rd_db_sqlite3, (collected_number)sqlite3_memory_used_current);

#ifdef DICT_WITH_STATS
        rrddim_set_by_pointer(st_memory, rd_collectors,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_collectors));

        rrddim_set_by_pointer(st_memory,rd_rrdhosts,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_rrdhost) + (collected_number)netdata_buffers_statistics.rrdhost_allocations_size);

        rrddim_set_by_pointer(st_memory, rd_rrdsets,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_rrdset));

        rrddim_set_by_pointer(st_memory, rd_rrddims,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_rrddim));

        rrddim_set_by_pointer(st_memory, rd_contexts,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_rrdcontext));

        rrddim_set_by_pointer(st_memory, rd_health,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_rrdhealth));

        rrddim_set_by_pointer(st_memory, rd_functions,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_functions) +
                              (collected_number)nrpc_methods_functions);

        rrddim_set_by_pointer(st_memory, rd_replication,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_replication) + replication_sender_allocated_memory());
#else
        uint64_t metadata =
            aral_by_size_used_bytes() +
            dictionary_stats_category_rrdhost.memory.dict + dictionary_stats_category_rrdhost.memory.index +
            dictionary_stats_category_rrdset.memory.dict + dictionary_stats_category_rrdset.memory.index +
            dictionary_stats_category_rrddim.memory.dict + dictionary_stats_category_rrddim.memory.index +
            dictionary_stats_category_rrdcontext.memory.dict + dictionary_stats_category_rrdcontext.memory.index +
            dictionary_stats_category_rrdhealth.memory.dict + dictionary_stats_category_rrdhealth.memory.index +
            dictionary_stats_category_functions.memory.dict + dictionary_stats_category_functions.memory.index +
            nrpc_methods_functions +
            dictionary_stats_category_replication.memory.dict + dictionary_stats_category_replication.memory.index +
            netdata_buffers_statistics.rrdhost_allocations_size +
            replication_sender_allocated_memory();

        rrddim_set_by_pointer(st_memory, rd_metadata, (collected_number)metadata);
#endif

        rrddim_set_by_pointer(st_memory, rd_uuid,
                              (collected_number)uuidmap_memory());

        // labels use dictionary like statistics, but it is not ARAL based dictionary
        rrddim_set_by_pointer(st_memory, rd_labels,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_rrdlabels));

        rrddim_set_by_pointer(st_memory, rd_ml,
                              (collected_number)pulse_ml_get_current_memory_usage());

        rrddim_set_by_pointer(st_memory, rd_strings,
                              (collected_number)(strings_memory + strings_index));

        rrddim_set_by_pointer(st_memory, rd_streaming,
                              (collected_number)netdata_buffers_statistics.rrdhost_senders + (collected_number)netdata_buffers_statistics.rrdhost_receivers);

        rrddim_set_by_pointer(st_memory, rd_buffers,
                              (collected_number)buffers_total);

        rrddim_set_by_pointer(st_memory, rd_workers,
                              (collected_number) workers_allocated_memory());

        rrddim_set_by_pointer(st_memory, rd_aral,
                              (collected_number)aral_by_size_structures_bytes());

        rrddim_set_by_pointer(st_memory, rd_judy,
                              (collected_number) judy_aral_structures());

        rrddim_set_by_pointer(st_memory, rd_slots,
                              (collected_number)__atomic_load_n(&rrd_slot_memory, __ATOMIC_RELAXED));


        rrddim_set_by_pointer(st_memory, rd_health_log,
                              (collected_number)health_log_memory);

        rrddim_set_by_pointer(st_memory, rd_other,
                              (collected_number)dictionary_stats_memory_total(dictionary_stats_category_other));

        rrdset_done(st_memory);
    }

    // ----------------------------------------------------------------------------------------------------------------

    {
        static RRDSET *st_memory_buffers = NULL;
        static RRDDIM *rd_buffer_dims[PULSE_BUFFERS_MAX] = { 0 };

        if (unlikely(!st_memory_buffers)) {
            st_memory_buffers = rrdset_create_localhost(
                "netdata",
                "memory_buffers",
                NULL,
                "Memory Usage",
                NULL,
                "Netdata Memory Buffers",
                "bytes",
                "netdata",
                "pulse",
                130102,
                pulse_update_every(),
                RRDSET_TYPE_STACKED);

            for(size_t i = 0; i < PULSE_BUFFERS_MAX; i++)
                rd_buffer_dims[i] = rrddim_add(st_memory_buffers, pulse_buffers_dimension[i], NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        for(size_t i = 0; i < PULSE_BUFFERS_MAX; i++)
            rrddim_set_by_pointer(st_memory_buffers, rd_buffer_dims[i], (collected_number)buffers[i]);

        rrdset_done(st_memory_buffers);
    }

    // ----------------------------------------------------------------------------------------------------------------

#ifdef ENABLE_DBENGINE
    OS_SYSTEM_MEMORY sm = os_system_memory_cached(OS_SYSTEM_MEMORY_MAX_AGE_UT);
    if (OS_SYSTEM_MEMORY_OK(sm) && dbengine_out_of_memory_protection) {
        static RRDSET *st_memory_available = NULL;
        static RRDDIM *rd_available = NULL;

        if (unlikely(!st_memory_available)) {
            st_memory_available = rrdset_create_localhost(
                "netdata",
                "out_of_memory_protection",
                NULL,
                "Memory Usage",
                NULL,
                "Out of Memory Protection",
                "bytes",
                "netdata",
                "pulse",
                130103,
                pulse_update_every(),
                RRDSET_TYPE_AREA);

            rd_available = rrddim_add(st_memory_available, "available", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        rrddim_set_by_pointer(
            st_memory_available, rd_available,
            (collected_number)sm.ram_available_bytes);

        rrdset_done(st_memory_available);
    }
#endif

    // ----------------------------------------------------------------------------------------------------------------
    // query memory budget
    //
    // without these, a misconfigured budget silently rejects traffic and nobody
    // can see why

    if(query_memory_budget_enabled()) {
        {
            static RRDSET *st_query_memory = NULL;
            static RRDDIM *rd_used = NULL, *rd_in_flight = NULL, *rd_budget = NULL;

            if (unlikely(!st_query_memory)) {
                st_query_memory = rrdset_create_localhost(
                    "netdata",
                    "queries_memory_budget",
                    NULL,
                    "Memory Usage",
                    NULL,
                    "Netdata Queries Memory Budget",
                    "bytes",
                    "netdata",
                    "pulse",
                    130104,
                    pulse_update_every(),
                    RRDSET_TYPE_LINE);

                rd_used = rrddim_add(st_query_memory, "used", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
                rd_in_flight = rrddim_add(st_query_memory, "in flight", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
                rd_budget = rrddim_add(st_query_memory, "budget", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            }

            // the budget is unbounded when every cap is disabled; report 0 rather
            // than a meaningless UINT64_MAX spike
            uint64_t budget = query_memory_budget_bytes();
            if(budget == UINT64_MAX)
                budget = 0;

            rrddim_set_by_pointer(st_query_memory, rd_used, (collected_number)query_memory_used_bytes());
            rrddim_set_by_pointer(st_query_memory, rd_in_flight, (collected_number)query_memory_in_flight_bytes());
            rrddim_set_by_pointer(st_query_memory, rd_budget, (collected_number)budget);

            rrdset_done(st_query_memory);
        }

        {
            static RRDSET *st_query_rejections = NULL;
            static RRDDIM *rd_rejected = NULL;

            if (unlikely(!st_query_rejections)) {
                st_query_rejections = rrdset_create_localhost(
                    "netdata",
                    "queries_rejected",
                    NULL,
                    "Memory Usage",
                    NULL,
                    "Netdata Queries Rejected For Memory",
                    "queries/s",
                    "netdata",
                    "pulse",
                    130107,
                    pulse_update_every(),
                    RRDSET_TYPE_LINE);

                rd_rejected = rrddim_add(st_query_rejections, "rejected", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            }

            rrddim_set_by_pointer(st_query_rejections, rd_rejected, (collected_number)query_memory_rejections());

            rrdset_done(st_query_rejections);
        }
    }

    // ----------------------------------------------------------------------------------------------------------------
}
