// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"

#define PAGEFILE_OBJECT_NAME "Paging File"
#define PAGEFILE_CHART_TYPE "mem"
#define PAGEFILE_CHART_ID_PREFIX "pagefile_"
#define PAGEFILE_CHART_ID_SUFFIX "usage"

// NT object-manager prefix some hosts report on instance names; split to avoid trigraph warnings.
#define PAGEFILE_NT_PREFIX "\\?" "?\\"

struct paging_file {
    // Presence marker for eviction: the file was enumerated in this cycle.
    usec_t last_collected;
    // Deduplication marker: a valid sample was charted in this cycle.
    usec_t last_sampled;

    RRDSET *st;
    RRDDIM *rd_free;
    RRDDIM *rd_used;

    COUNTER_DATA usage;
};

static DICTIONARY *paging_files = NULL;

static void paging_file_obsolete_chart(struct paging_file *pf)
{
    rrdset_is_obsolete___safe_from_collector_thread(pf->st);
    pf->st = NULL;
    pf->rd_free = NULL;
    pf->rd_used = NULL;
}

static void paging_file_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    paging_file_obsolete_chart(value);
}

static void paging_file_insert_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct paging_file *pf = value;

    // PERF_RAW_FRACTION: the value is pages in use, its base is the file size in pages.
    pf->usage.key = "% Usage";
}

static void initialize(void)
{
    paging_files = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct paging_file));

    dictionary_register_insert_callback(paging_files, paging_file_insert_cb, NULL);
    dictionary_register_delete_callback(paging_files, paging_file_delete_cb, NULL);
}

static void paging_file_chart(struct paging_file *pf, const char *path, uint64_t used_bytes, uint64_t free_bytes, int update_every)
{
    if (unlikely(!pf->st)) {
        // The path is truncated to fit the ID limit; the hash of the full path keeps truncated IDs unique.
        char id[RRD_ID_LENGTH_MAX + 1];
        windows_plugin_instance_chart_id(
            id,
            sizeof(id),
            sizeof(PAGEFILE_CHART_TYPE) - 1,
            PAGEFILE_CHART_ID_PREFIX,
            path,
            PAGEFILE_CHART_ID_SUFFIX,
            sizeof(PAGEFILE_CHART_ID_SUFFIX) - 1);

        pf->st = rrdset_create_localhost(
            PAGEFILE_CHART_TYPE,
            id,
            NULL,
            "pagefile",
            "mem.pagefile_usage",
            "Paging file usage",
            "bytes",
            PLUGIN_WINDOWS_NAME,
            "PerflibPagingFile",
            NETDATA_CHART_PRIO_MEM_SWAP + 1,
            update_every,
            RRDSET_TYPE_STACKED);

        pf->rd_free = rrddim_add(pf->st, "free", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        pf->rd_used = rrddim_add(pf->st, "used", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

        rrdlabels_add(pf->st->rrdlabels, "pagefile", path, RRDLABEL_SRC_AUTO);
    }

    // A file removed and re-added reuses the chart that was marked obsolete.
    rrdset_isnot_obsolete___safe_from_collector_thread(pf->st);
    rrddim_set_by_pointer(pf->st, pf->rd_free, (collected_number)free_bytes);
    rrddim_set_by_pointer(pf->st, pf->rd_used, (collected_number)used_bytes);
    rrdset_done(pf->st);
}

static void paging_files_evict(usec_t now_ut, bool all)
{
    perflib_dictionary_remove_stale(paging_files, offsetof(struct paging_file, last_collected), now_ut, all);
}

static void do_paging_files(PERF_DATA_BLOCK *pDataBlock, int update_every)
{
    usec_t now_ut = now_monotonic_usec();

    PERF_OBJECT_TYPE *pObjectType = perflibFindObjectTypeByName(pDataBlock, PAGEFILE_OBJECT_NAME);
    if (!pObjectType) {
        // The query succeeded without the object, so no paging file remains.
        paging_files_evict(now_ut, true);
        return;
    }

    const uint64_t page_size = os_get_system_page_size();
    bool complete = true;
    PERF_INSTANCE_DEFINITION *pi = NULL;
    for (LONG i = 0; i < pObjectType->NumInstances; i++) {
        pi = perflibForEachInstance(pDataBlock, pObjectType, pi);
        if (!pi) {
            complete = false;
            break;
        }

        // Without a name the file cannot be matched, so removals cannot be proven this cycle.
        if (!getInstanceName(pDataBlock, pObjectType, pi, windows_shared_buffer, sizeof(windows_shared_buffer))) {
            complete = false;
            continue;
        }

        if (strcasecmp(windows_shared_buffer, "_Total") == 0)
            continue;

        const char *path = windows_shared_buffer;
        if (strncmp(path, PAGEFILE_NT_PREFIX, sizeof(PAGEFILE_NT_PREFIX) - 1) == 0)
            path += sizeof(PAGEFILE_NT_PREFIX) - 1;

        if (!*path) {
            complete = false;
            continue;
        }

        struct paging_file *pf = dictionary_set(paging_files, path, NULL, sizeof(*pf));
        if (!pf) {
            complete = false;
            continue;
        }

        pf->last_collected = now_ut;

        // Two instances normalizing to the same path: keep the first valid sample of this cycle, so an
        // invalid first instance does not hide a valid second one.
        if (pf->last_sampled == now_ut)
            continue;

        // An unreadable or invalid sample leaves a gap instead of reporting zero.
        if (!perflibGetInstanceCounter(pDataBlock, pObjectType, pi, &pf->usage) ||
            pf->usage.current.CounterType != PERF_RAW_FRACTION)
            continue;

        // Both values are 32-bit page counts, so the byte products fit in 64 bits.
        const uint64_t used_pages = pf->usage.current.Data;
        const uint64_t size_pages = (uint64_t)pf->usage.current.Time;
        if (!size_pages || used_pages > size_pages)
            continue;

        pf->last_sampled = now_ut;
        paging_file_chart(
            pf, path, used_pages * page_size, (size_pages - used_pages) * page_size, update_every);
    }

    if (complete)
        paging_files_evict(now_ut, false);
}

int do_PerflibPagingFile(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;

    if (unlikely(!initialized)) {
        initialize();
        initialized = true;
    }

    // Returning nonzero disables the module for good; keep probing instead.
    DWORD id = RegistryFindIDByName(PAGEFILE_OBJECT_NAME);
    if (id == PERFLIB_REGISTRY_NAME_NOT_FOUND)
        return 0;

    PERF_DATA_BLOCK *pDataBlock = perflibGetPerformanceData(id);
    if (!pDataBlock)
        return 0;

    do_paging_files(pDataBlock, update_every);

    return 0;
}

void do_PerflibPagingFile_cleanup(void)
{
    if (paging_files) {
        dictionary_destroy(paging_files);
        paging_files = NULL;
    }
}
