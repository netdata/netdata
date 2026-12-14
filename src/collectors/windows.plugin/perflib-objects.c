// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

#define _COMMON_PLUGIN_NAME "windows.plugin"
#define _COMMON_PLUGIN_MODULE_NAME "PerflibObjects"
#include "../common-contexts/common-contexts.h"

static struct perflib_chart objects_charts[] = {
    {
        .type = "system",
        .id = "ipc_mutexes",
        .family = "ipc",
        .context = "system.ipc_mutexes",
        .title = "IPC Mutexes",
        .units = "mutexes",
        .priority = NETDATA_CHART_PRIO_SYSTEM_IPC_SEMAPHORES + 1,
        .chart_type = RRDSET_TYPE_AREA,
        PERFLIB_DIMS(PERFLIB_DIM("Mutexes", "mutexes", 1, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

static bool do_objects(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "Objects");
    if (!pObjectType)
        return false;

    static COUNTER_DATA semaphores = {.key = "Semaphores"};

    if (perflibGetObjectCounter(pDataBlock, pObjectType, &semaphores)) {
        ULONGLONG sem = (ULONGLONG)semaphores.current.Data;
        common_semaphore_ipc(sem, (NETDATA_DOUBLE)WINDOWS_MAX_KERNEL_OBJECT, _COMMON_PLUGIN_MODULE_NAME, update_every);
    }

    perflib_charts_collect(
        objects_charts,
        _countof(objects_charts),
        NULL,
        _COMMON_PLUGIN_MODULE_NAME,
        pDataBlock,
        pObjectType,
        perflibGetObjectCounter,
        update_every);

    return true;
}

int do_PerflibObjects(int update_every, usec_t dt __maybe_unused)
{
    DWORD id = RegistryFindIDByName("Objects");
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    do_objects(pDataBlock, update_every);

    return 0;
}
