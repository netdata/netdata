// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

#define _COMMON_PLUGIN_NAME "windows.plugin"
#define _COMMON_PLUGIN_MODULE_NAME "PerflibMemory"
#include "../common-contexts/common-contexts.h"

// Swap pages in/out, converted to KiB/s: memory_init() multiplies these multipliers by the page size before the
// chart is created.
static struct perflib_chart_dim memory_swapio_dims[] = {
    PERFLIB_DIM("Pages Input/sec", "in", 1, 1024, RRD_ALGORITHM_INCREMENTAL),
    PERFLIB_DIM("Pages Output/sec", "out", -1, 1024, RRD_ALGORITHM_INCREMENTAL),
};

// Every Memory chart except the two common-contexts ones, in collection (and creation) order.
static struct perflib_chart memory_charts[] = {
    {
        .id = "swap_operations",
        .family = "swap",
        .context = "mem.swap_iops",
        .title = "Swap Operations",
        .units = "operations/s",
        .priority = NETDATA_CHART_PRIO_MEM_SWAP_CALLS,
        .chart_type = RRDSET_TYPE_STACKED,
        PERFLIB_DIMS(
            PERFLIB_DIM("Page Reads/sec", "read", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Page Writes/sec", "write", 1, -1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "swapio",
        .family = "swap",
        .context = "mem.swapio",
        .title = "Swap I/O",
        .units = "KiB/s",
        .priority = NETDATA_CHART_PRIO_MEM_SWAPIO,
        .chart_type = RRDSET_TYPE_AREA,
        .dims = memory_swapio_dims,
        .dim_count = _countof(memory_swapio_dims),
    },
    {
        .id = "committed",
        .family = "mem",
        .context = "mem.committed",
        .title = "Committed Memory",
        .units = "bytes",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_COMMITTED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Committed Bytes", "committed", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Commit Limit", "limit", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "system_cache",
        .family = "mem",
        .context = "mem.system_cache",
        .title = "System Cache Memory",
        .units = "bytes",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_CACHE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Cache Bytes", "cache", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Cache Bytes Peak", "peak", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("System Cache Resident Bytes", "resident", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "page_lists",
        .family = "mem",
        .context = "mem.page_lists",
        .title = "Memory Page Lists",
        .units = "bytes",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_PAGE_LISTS,
        .chart_type = RRDSET_TYPE_STACKED,
        PERFLIB_DIMS(
            PERFLIB_DIM("Free & Zero Page List Bytes", "free", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Modified Page List Bytes", "modified", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Standby Cache Core Bytes", "standby_core", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Standby Cache Normal Priority Bytes", "standby_normal", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Standby Cache Reserve Bytes", "standby_reserve", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "system_pool",
        .family = "mem",
        .context = "mem.system_pool_size",
        .title = "System Memory Pool",
        .units = "bytes",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_POOL,
        .chart_type = RRDSET_TYPE_STACKED,
        PERFLIB_DIMS(
            PERFLIB_DIM("Pool Paged Bytes", "paged", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Pool Nonpaged Bytes", "non-paged", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "system_pool_paged",
        .family = "mem",
        .context = "mem.system_pool_paged",
        .title = "Paged System Memory Pool",
        .units = "bytes",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_POOL_PAGED,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Pool Paged Resident Bytes", "resident", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "system_pool_allocs",
        .family = "mem",
        .context = "mem.system_pool_allocs",
        .title = "System Pool Allocations",
        .units = "allocations/s",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_POOL_ALLOCS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Pool Paged Allocs", "paged", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Pool Nonpaged Allocs", "non-paged", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "free_system_page_table_entries",
        .family = "mem",
        .context = "mem.system_page_table_entries",
        .title = "Unused page table entries.",
        .units = "pages",
        .priority = NETDATA_CHART_PRIO_MEM_FREE_SYSTEM_PAGE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Free System Page Table Entries", "free", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "system_code",
        .family = "mem",
        .context = "mem.system_code",
        .title = "System Code Memory",
        .units = "bytes",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_CODE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("System Code Resident Bytes", "resident", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("System Code Total Bytes", "total", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "system_drivers",
        .family = "mem",
        .context = "mem.system_drivers",
        .title = "System Driver Memory",
        .units = "bytes",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_DRIVERS,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("System Driver Resident Bytes", "resident", 1, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("System Driver Total Bytes", "total", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
    {
        .id = "page_faults_breakdown",
        .family = "page faults",
        .context = "mem.page_faults_breakdown",
        .title = "Memory Page Fault Breakdown",
        .units = "faults/s",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_PGFAULTS_DETAIL,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Cache Faults/sec", "cache", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Demand Zero Faults/sec", "demand_zero", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Transition Faults/sec", "transition", 1, 1, RRD_ALGORITHM_INCREMENTAL),
            PERFLIB_DIM("Write Copies/sec", "write_copies", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
    {
        .id = "transition_repurposed",
        .family = "page faults",
        .context = "mem.transition_repurposed",
        .title = "Transition Pages Repurposed",
        .units = "pages/s",
        .priority = NETDATA_CHART_PRIO_MEM_SYSTEM_TRANSITION,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Transition Pages RePurposed/sec", "repurposed", 1, 1, RRD_ALGORITHM_INCREMENTAL)),
    },
};

static void memory_init(void)
{
    collected_number page_size = (collected_number)os_get_system_page_size();
    for (size_t i = 0; i < _countof(memory_swapio_dims); i++)
        memory_swapio_dims[i].multiplier *= page_size;
}

static bool do_memory(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "Memory");
    if (!pObjectType)
        return false;

    static COUNTER_DATA pagesPerSec = {.key = "Pages/sec"};
    static COUNTER_DATA pageFaultsPerSec = {.key = "Page Faults/sec"};

    if (perflibGetObjectCounter(pDataBlock, pObjectType, &pageFaultsPerSec) &&
        perflibGetObjectCounter(pDataBlock, pObjectType, &pagesPerSec)) {
        ULONGLONG total = pageFaultsPerSec.current.Data;
        ULONGLONG major = pagesPerSec.current.Data;
        ULONGLONG minor = (total > major) ? total - major : 0;
        common_mem_pgfaults(minor, major, update_every);
    }

    static COUNTER_DATA availableBytes = {.key = "Available Bytes"};
    static COUNTER_DATA availableKBytes = {.key = "Available KBytes"};
    static COUNTER_DATA availableMBytes = {.key = "Available MBytes"};
    ULONGLONG available_bytes = 0;

    if (perflibGetObjectCounter(pDataBlock, pObjectType, &availableBytes))
        available_bytes = availableBytes.current.Data;
    else if (perflibGetObjectCounter(pDataBlock, pObjectType, &availableKBytes))
        available_bytes = availableKBytes.current.Data * 1024;
    else if (perflibGetObjectCounter(pDataBlock, pObjectType, &availableMBytes))
        available_bytes = availableMBytes.current.Data * 1024 * 1024;

    common_mem_available(available_bytes, update_every);

    perflib_charts_collect(
        memory_charts,
        _countof(memory_charts),
        "mem",
        "PerflibMemory",
        pDataBlock,
        pObjectType,
        perflibGetObjectCounter,
        update_every);

    return true;
}

int do_PerflibMemory(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;

    if (unlikely(!initialized)) {
        memory_init();
        initialized = true;
    }

    DWORD id = RegistryFindIDByName("Memory");
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    if (!do_memory(pDataBlock, update_every))
        return 0;

    return 0;
}
