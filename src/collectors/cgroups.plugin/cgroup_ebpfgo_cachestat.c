// SPDX-License-Identifier: GPL-3.0-or-later

#include "cgroup-internals.h"
#include "cgroup_ebpfgo_shared_memory.h"

#if defined(OS_LINUX)
#include <fcntl.h>
#include <sys/stat.h>
#include <unistd.h>

static bool cgroup_ebpfgo_cachestat_snapshot_ready = false;

void cgroup_ebpfgo_cachestat_set_snapshot_ready(bool ready)
{
    cgroup_ebpfgo_cachestat_snapshot_ready = ready;
}

static procfile *cgroup_ebpfgo_open_procfile_fd(const char *path);

procfile *cgroup_ebpfgo_open_nonempty_procs_file(char *path_buf, size_t path_buf_size, const char *cg_id)
{
    struct stat buf;
    const char *bases[] = {
        cgroup_unified_base,
        cgroup_cpuset_base,
        cgroup_blkio_base,
        cgroup_memory_base,
        cgroup_cpuacct_base,
    };
    char best_path[FILENAME_MAX + 1] = "";
    procfile *best = NULL;
    size_t best_lines = 0;

    if (cgroup_use_unified_cgroups) {
        snprintfz(path_buf, path_buf_size - 1, "%s%s", cgroup_unified_base, cg_id);
        if (stat(path_buf, &buf) == 0) {
            procfile *ff = cgroup_ebpfgo_open_procfile_fd(path_buf);
            if (ff) {
                ff = procfile_readall(ff);
                if (ff) {
                    size_t lines = procfile_lines(ff);
                    if (lines > 0) {
                        snprintfz(best_path, sizeof(best_path) - 1, "%s", path_buf);
                        best = ff;
                    } else {
                        procfile_close(ff);
                    }
                }
            }
        }

        if (best) {
            snprintfz(path_buf, path_buf_size - 1, "%s", best_path);
            return best;
        }

        path_buf[0] = '\0';
        return NULL;
    }

    for (size_t i = 0; i < sizeof(bases) / sizeof(bases[0]); i++) {
        const char *base = bases[i];

        if (!base)
            continue;

        snprintfz(path_buf, path_buf_size - 1, "%s%s", base, cg_id);
        if (stat(path_buf, &buf) != 0)
            continue;

        procfile *ff = cgroup_ebpfgo_open_procfile_fd(path_buf);
        if (!ff)
            continue;

        ff = procfile_readall(ff);
        if (!ff)
            continue;

        size_t lines = procfile_lines(ff);
        if (lines == 0) {
            procfile_close(ff);
            continue;
        }

        if (!best || lines > best_lines) {
            if (best)
                procfile_close(best);
            best = ff;
            best_lines = lines;
            snprintfz(best_path, sizeof(best_path) - 1, "%s", path_buf);
        } else {
            procfile_close(ff);
        }
    }

    if (best) {
        snprintfz(path_buf, path_buf_size - 1, "%s", best_path);
        return best;
    }

    path_buf[0] = '\0';
    return NULL;
}

static procfile *cgroup_ebpfgo_open_procfile_fd(const char *path)
{
    int dirfd = open(path, O_RDONLY | O_CLOEXEC | O_DIRECTORY);
    if (dirfd < 0)
        return NULL;

    int fd = openat(dirfd, "cgroup.procs", O_RDONLY | O_CLOEXEC);
    close(dirfd);
    if (fd < 0)
        return NULL;

    char fd_path[64];
    snprintfz(fd_path, sizeof(fd_path), "/proc/self/fd/%d", fd);

    procfile *ff = procfile_open_no_log(fd_path, " \t:", PROCFILE_FLAG_DEFAULT);
    if (!ff) {
        close(fd);
        return NULL;
    }

    close(fd);

    return ff;
}

/* Refreshes the shared memory snapshot.  Returns true if valid data is
 * available.  The caller (sys_fs_cgroup.c) reads the per-module flags via
 * cgroup_ebpfgo_shared_memory_flags() and then calls
 * cgroup_ebpfgo_cachestat_set_snapshot_ready() accordingly. */
bool cgroup_ebpfgo_cachestat_refresh(void)
{
    bool ready = cgroup_ebpfgo_shared_memory_refresh();
    if (ready && !(cgroup_ebpfgo_shared_memory_flags() & EBPFGO_SHM_FLAG_CACHESTAT))
        cgroup_ebpfgo_cachestat_cleanup();

    return ready;
}

// A charge follows the published PID interval across membership changes.
typedef struct {
    ebpfgo_cachestat_interval_t interval;
    bool matched;
} cachestat_charge_t;

DEFINE_JUDYL_TYPED(CACHESTAT_CHARGES, cachestat_charge_t *);
static CACHESTAT_CHARGES_JudyLSet charges_by_pid;

static void free_charge(Word_t pid __maybe_unused, cachestat_charge_t *charge, void *data __maybe_unused)
{
    freez(charge);
}

void cgroup_ebpfgo_cachestat_cleanup(void)
{
    CACHESTAT_CHARGES_FREE(&charges_by_pid, free_charge, NULL);
}

static bool take_pid_interval(const struct ebpf_pid_stat *item)
{
    const struct ebpf_publish_cachestat *sample = &item->cachestat;
    if (!sample->ct || (!sample->hit && !sample->miss && !sample->dirty))
        return false;

    cachestat_charge_t *charge = CACHESTAT_CHARGES_GET(&charges_by_pid, item->pid);
    if (!charge) {
        charge = callocz(1, sizeof(*charge));
        if (unlikely(!CACHESTAT_CHARGES_SET(&charges_by_pid, item->pid, charge))) {
            freez(charge);
            return false;
        }
    }

    charge->matched = true;
    return ebpfgo_cachestat_take_interval(&charge->interval, sample);
}

static void prune_charges(void)
{
    Word_t pid = 0;
    for (cachestat_charge_t *charge = CACHESTAT_CHARGES_FIRST(&charges_by_pid, &pid);
         charge; charge = CACHESTAT_CHARGES_NEXT(&charges_by_pid, &pid)) {
        if (charge->matched) {
            charge->matched = false;
            continue;
        }

        // Even while a PID is outside monitored groups, its published interval can return.
        const struct ebpf_pid_stat *item = cgroup_ebpfgo_shared_memory_lookup((pid_t)pid);
        if (item && ebpfgo_cachestat_same_interval(&charge->interval, &item->cachestat))
            continue;

        if (CACHESTAT_CHARGES_DEL(&charges_by_pid, pid))
            freez(charge);
    }
}

static void cgroup_ebpfgo_cachestat_sum_pids(struct cgroup *cg)
{
    cgroup_ebpfgo_publish_cachestat_t interval = {0};

    for (size_t i = 0; i < cg->ebpf_pids_count; i++) {
        const struct ebpf_pid_stat *item = cgroup_ebpfgo_shared_memory_lookup(cg->ebpf_pids[i]);
        if (!item || !take_pid_interval(item))
            continue;

        interval.hit += item->cachestat.hit;
        interval.miss += item->cachestat.miss;
        interval.dirty += item->cachestat.dirty;
    }

    interval.ratio = ebpfgo_cachestat_hit_ratio(interval.hit, interval.miss);
    cg->cachestat = interval;
}

void cgroup_ebpfgo_refresh_pid_lists(void)
{
    char path_buf[FILENAME_MAX + 1];
    for (struct cgroup *cg = cgroup_root; cg; cg = cg->next) {
        cg->ebpf_pids       = NULL;
        cg->ebpf_pids_count = 0;

        if (unlikely(!cg->enabled || cg->pending_renames))
            continue;

        procfile *ff = cgroup_ebpfgo_open_nonempty_procs_file(
            path_buf, sizeof(path_buf), cg->id);
        if (!ff)
            continue;

        size_t lines = procfile_lines(ff);
        if (lines > 0) {
            pid_t *pids = mallocz(lines * sizeof(pid_t));
            size_t count = 0;
            for (size_t l = 0; l < lines; l++) {
                pid_t pid = (pid_t)str2l(procfile_lineword(ff, l, 0));
                if (pid > 0)
                    pids[count++] = pid;
            }
            if (count > 0) {
                cg->ebpf_pids       = pids;
                cg->ebpf_pids_count = count;
            } else {
                freez(pids);
            }
        }

        /* Procfile closed immediately — data is in ebpf_pids; no FD held. */
        procfile_close(ff);
    }
}

void cgroup_ebpfgo_release_pid_lists(void)
{
    for (struct cgroup *cg = cgroup_root; cg; cg = cg->next) {
        freez(cg->ebpf_pids);
        cg->ebpf_pids       = NULL;
        cg->ebpf_pids_count = 0;
    }
}

void cgroup_ebpfgo_cachestat_update_locked(void)
{
    for (struct cgroup *cg = cgroup_root; cg; cg = cg->next) {
        if (unlikely(!cg->enabled || cg->pending_renames))
            continue;

        cgroup_ebpfgo_cachestat_sum_pids(cg);
    }
    prune_charges();
}

void cgroup_ebpfgo_cachestat_update_charts(struct cgroup *cg)
{
    if (!cg)
        return;

    if (!cg->enabled || cg->pending_renames)
        return;

    if (unlikely(!cgroup_ebpfgo_cachestat_snapshot_ready))
        return;

    // Don't create charts until the cgroup has actual page-cache activity.
    // Once st_cachestat_ratio exists the guard is skipped — charts persist even on idle.
    if (!cg->st_cachestat_ratio && !cg->cachestat.dirty && !cg->cachestat.hit && !cg->cachestat.miss)
        return;

    const bool is_service = is_cgroup_systemd_service(cg);
    const char *ratio_context = is_service ? "systemd.service.cachestat_ratio" : "cgroup.cachestat_ratio";
    const char *dirty_context = is_service ? "systemd.service.cachestat_dirties" : "cgroup.cachestat_dirties";
    const char *hit_context = is_service ? "systemd.service.cachestat_hits" : "cgroup.cachestat_hits";
    const char *miss_context = is_service ? "systemd.service.cachestat_misses" : "cgroup.cachestat_misses";
    const int prio = (is_service ? NETDATA_CHART_PRIO_CGROUPS_SYSTEMD : NETDATA_CHART_PRIO_CGROUPS_CONTAINERS) + 5200;

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_cachestat_ratio,
        "cachestat_ratio",
        "Hit ratio",
        "page_cache",
        ratio_context,
        "ratio",
        "%",
        prio,
        1,
        (collected_number)cg->cachestat.ratio);

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_cachestat_dirties,
        "cachestat_dirties",
        "Number of dirty pages",
        "page_cache",
        dirty_context,
        "dirty",
        "page/s",
        prio + 1,
        cgroup_update_every,
        (collected_number)cg->cachestat.dirty);

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_cachestat_hits,
        "cachestat_hits",
        "Number of accessed files",
        "page_cache",
        hit_context,
        "hit",
        "hits/s",
        prio + 2,
        cgroup_update_every,
        (collected_number)cg->cachestat.hit);

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_cachestat_misses,
        "cachestat_misses",
        "Files out of page cache",
        "page_cache",
        miss_context,
        "miss",
        "misses/s",
        prio + 3,
        cgroup_update_every,
        (collected_number)cg->cachestat.miss);
}

#endif
