// SPDX-License-Identifier: GPL-3.0-or-later

#include "cgroup-internals.h"
#include "cgroup_ebpfgo_shared_memory.h"

#if defined(OS_LINUX)
#include "cgroup_ebpfgo_pid_charge.h"

// Snapshot readiness is set externally to share the single SHM refresh
// performed by cgroup_ebpfgo_cachestat_refresh() each tick.
static bool cgroup_ebpfgo_dcstat_snapshot_ready = false;

void cgroup_ebpfgo_dcstat_set_snapshot_ready(bool ready)
{
    cgroup_ebpfgo_dcstat_snapshot_ready = ready;
}

static inline uint64_t cgroup_ebpfgo_dcstat_delta(uint64_t current, uint64_t previous)
{
    return (current > previous) ? current - previous : 0;
}

// Both dcstat publishers issue a fresh ct when a PID's counters advance.
typedef struct {
    cgroup_pid_charge_t charge;
    uint64_t ct;
} dcstat_charge_t;

static PID_CHARGES_JudyLSet charges_by_pid;

void cgroup_ebpfgo_dcstat_cleanup(void)
{
    cgroup_pid_charges_clear(&charges_by_pid);
}

static bool still_published(const void *entry, const struct ebpf_pid_stat *item)
{
    const dcstat_charge_t *charge = entry;
    return charge->ct == item->dc.ct;
}

static void cgroup_ebpfgo_dcstat_sum_pids(struct cgroup *cg)
{
    uint64_t reference = 0;
    uint64_t slow = 0;
    uint64_t not_found = 0;

    for (size_t i = 0; i < cg->ebpf_pids_count; i++) {
        pid_t pid = cg->ebpf_pids[i];

        const struct ebpf_pid_stat *item = cgroup_ebpfgo_shared_memory_lookup(pid);
        if (!item)
            continue;

        const struct ebpf_publish_dcstat *dc = &item->dc;

        if (!dc->ct)
            continue;

        uint64_t refs = cgroup_ebpfgo_dcstat_delta(dc->curr.cache_access, dc->prev.cache_access);
        uint64_t lookups = cgroup_ebpfgo_dcstat_delta(dc->curr.file_system, dc->prev.file_system);
        uint64_t misses = cgroup_ebpfgo_dcstat_delta(dc->curr.not_found, dc->prev.not_found);
        if (!refs && !lookups && !misses)
            continue;

        dcstat_charge_t *charge = cgroup_pid_charge_get(&charges_by_pid, item->pid, sizeof(*charge));
        if (!charge || charge->ct == dc->ct)
            continue;

        charge->ct = dc->ct;
        reference += refs;
        slow += lookups;
        not_found += misses;
    }

    cg->dcstat.reference = (long long)reference;
    cg->dcstat.slow = (long long)slow;
    cg->dcstat.not_found = (long long)not_found;

    // Idle convention of the C dcstat collector: no lookups this interval means
    // a ratio of 0 (cachestat deliberately reports 100 in its idle case).
    cg->dcstat.ratio = 0;
    if (reference) {
        uint64_t successful = (reference > not_found) ? reference - not_found : 0;
        cg->dcstat.ratio = (long long)((successful * 100) / reference);
    }
}

void cgroup_ebpfgo_dcstat_update_locked(void)
{
    for (struct cgroup *cg = cgroup_root; cg; cg = cg->next) {
        if (unlikely(!cg->enabled || cg->pending_renames))
            continue;

        cgroup_ebpfgo_dcstat_sum_pids(cg);
    }
    cgroup_pid_charges_prune(&charges_by_pid, still_published);
}

void cgroup_ebpfgo_dcstat_update_charts(struct cgroup *cg)
{
    if (!cg)
        return;

    if (!cg->enabled || cg->pending_renames)
        return;

    if (unlikely(!cgroup_ebpfgo_dcstat_snapshot_ready))
        return;

    // Keep directory-cache charts visible for every live cgroup while dcstat is publishing,
    // including groups with no PID row or no lookups this interval.
    const bool is_service = is_cgroup_systemd_service(cg);
    const char *ratio_context = is_service ? "systemd.service.dc_ratio" : "cgroup.dc_ratio";
    const char *reference_context = is_service ? "systemd.service.dc_reference" : "cgroup.dc_reference";
    const char *not_cache_context = is_service ? "systemd.service.dc_not_cache" : "cgroup.dc_not_cache";
    const char *not_found_context = is_service ? "systemd.service.dc_not_found" : "cgroup.dc_not_found";
    const int prio = (is_service ? NETDATA_CHART_PRIO_CGROUPS_SYSTEMD : NETDATA_CHART_PRIO_CGROUPS_CONTAINERS) + 5700;

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_dcstat_ratio,
        "dc_hit_ratio",
        "Percentage of directory lookups resolved by the cache",
        "directory_cache",
        ratio_context,
        "ratio",
        "%",
        prio,
        1,
        (collected_number)cg->dcstat.ratio);

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_dcstat_reference,
        "dc_reference",
        "Count file access",
        "directory_cache",
        reference_context,
        "reference",
        "files",
        prio + 1,
        1,
        (collected_number)cg->dcstat.reference);

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_dcstat_not_cache,
        "dc_not_cache",
        "Files not present inside directory cache",
        "directory_cache",
        not_cache_context,
        "slow",
        "files",
        prio + 2,
        1,
        (collected_number)cg->dcstat.slow);

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_dcstat_not_found,
        "dc_not_found",
        "Files not found",
        "directory_cache",
        not_found_context,
        "miss",
        "files",
        prio + 3,
        1,
        (collected_number)cg->dcstat.not_found);
}

#endif
