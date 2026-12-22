// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

#define _COMMON_PLUGIN_NAME "windows.plugin"
#define _COMMON_PLUGIN_MODULE_NAME "PerflibProcesses"
#include "../common-contexts/common-contexts.h"

static struct perflib_chart processes_charts[] = {
    {
        .type = "system",
        .id = "processor_queue",
        .family = "system",
        .context = "system.processor_queue_length",
        .title = "The number of threads in the processor queue.",
        .units = "threads",
        .priority = NETDATA_CHART_PRIO_SYSTEM_THREAD_QUEUE,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(PERFLIB_DIM("Processor Queue Length", "threads", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

static bool do_processes(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "System");
    if (!pObjectType)
        return false;

    static COUNTER_DATA processesRunning = {.key = "Processes"};
    static COUNTER_DATA contextSwitchPerSec = {.key = "Context Switches/sec"};
    static COUNTER_DATA threads = {.key = "Threads"};

    if (perflibGetObjectCounter(pDataBlock, pObjectType, &processesRunning)) {
        ULONGLONG running = processesRunning.current.Data;
        common_system_processes(running, update_every);
    }

    if (perflibGetObjectCounter(pDataBlock, pObjectType, &contextSwitchPerSec)) {
        ULONGLONG contexts = contextSwitchPerSec.current.Data;
        common_system_context_switch(contexts, update_every);
    }

    if (perflibGetObjectCounter(pDataBlock, pObjectType, &threads)) {
        ULONGLONG totalThreads = threads.current.Data;
        common_system_threads(totalThreads, update_every);
    }

    perflib_charts_collect(
        processes_charts,
        _countof(processes_charts),
        NULL,
        _COMMON_PLUGIN_MODULE_NAME,
        pDataBlock,
        pObjectType,
        perflibGetObjectCounter,
        update_every);

    return true;
}

int do_PerflibProcesses(int update_every, usec_t dt __maybe_unused)
{
    DWORD id = RegistryFindIDByName("System");
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    do_processes(pDataBlock, update_every);

    return 0;
}
