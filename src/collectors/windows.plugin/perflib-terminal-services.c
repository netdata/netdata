// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

static struct perflib_chart terminal_services_charts[] = {
    {
        .type = "terminal_services",
        .id = "sessions",
        .family = "sessions",
        .context = "terminal_services.sessions",
        .title = "Terminal Services sessions",
        .units = "sessions",
        .priority = PRIO_TERMINAL_SERVICES_SESSIONS,
        .chart_type = RRDSET_TYPE_STACKED,
        PERFLIB_DIMS(
            PERFLIB_DIM_TYPED("Active Sessions", "active", NULL, 1, 1),
            PERFLIB_DIM_TYPED("Inactive Sessions", "inactive", NULL, 1, 1)),
    },
};

int do_PerflibTerminalServices(int update_every, usec_t dt __maybe_unused)
{
    DWORD id = RegistryFindIDByName("Terminal Services");
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "Terminal Services");
    if (!pObjectType)
        return 0;

    perflib_charts_collect(
        terminal_services_charts,
        _countof(terminal_services_charts),
        NULL,
        "PerflibTerminalServices",
        pDataBlock,
        pObjectType,
        perflibGetObjectCounter,
        update_every);

    return 0;
}
