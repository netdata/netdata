// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

// One chart per NUMA node: numa_node_mem_usage.numa_node_<node>_mem_usage.
static const struct perflib_chart numa_charts[] = {
    {
        .id = "mem_usage",
        .family = "numa",
        .context = "mem.numa_node_mem_usage",
        .title = "NUMA Node Memory Usage",
        .units = "bytes",
        .priority = NETDATA_CHART_PRIO_MEM_NUMA_NODES_MEMINFO,
        .chart_type = RRDSET_TYPE_LINE,
        PERFLIB_DIMS(
            PERFLIB_DIM("Free & Zero Page List MBytes", "free", MEGA_FACTOR, 1, RRD_ALGORITHM_ABSOLUTE),
            PERFLIB_DIM("Standby List MBytes", "standby", MEGA_FACTOR, 1, RRD_ALGORITHM_ABSOLUTE)),
    },
};

static const struct perflib_instance_chart_set numa_set = PERFLIB_INSTANCE_CHART_SET(
    numa_charts,
    .type = "numa_node_mem_usage",
    .module = "PerflibNUMA",
    .id_prefix = "numa_node_",
    .label_key = "node");

struct netdata_numa {
    struct perflib_instance_charts charts;
};

static DICTIONARY *numa_dict = NULL;

static void initialize(void)
{
    numa_dict = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct netdata_numa));
}

static bool do_numa(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, "NUMA Node Memory");
    if (!pObjectType)
        return false;

    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi)
            break;

        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer)))
            strncpyz(windows_shared_buffer, "[unknown]", sizeof(windows_shared_buffer) - 1);

        if (strcasecmp(windows_shared_buffer, "_Total") == 0)
            continue;

        struct netdata_numa *nn = dictionary_set(numa_dict, windows_shared_buffer, NULL, sizeof(*nn));

        struct perflib_instance inst = {.pDataBlock = pDataBlock, .pObjectType = pObjectType, .pi = pi, .data = nn};
        perflib_instance_charts_collect(
            &numa_set, &nn->charts, windows_shared_buffer, windows_shared_buffer, &inst, update_every);
    }

    return true;
}

int do_PerflibNUMA(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;

    if (unlikely(!initialized)) {
        initialize();
        initialized = true;
    }

    DWORD id = RegistryFindIDByName("NUMA Node Memory");
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return -1;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    do_numa(pDataBlock, update_every);

    return 0;
}
