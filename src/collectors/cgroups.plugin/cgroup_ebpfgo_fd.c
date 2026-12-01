// SPDX-License-Identifier: GPL-3.0-or-later

#include "cgroup-internals.h"
#include "cgroup_ebpfgo_fd.h"
#include "cgroup_ebpfgo_shared_memory.h"

#if defined(OS_LINUX)

// Snapshot readiness is set externally to share the single SHM refresh
// performed by cgroup_ebpfgo_cachestat_refresh() each tick.
static bool cgroup_ebpfgo_fd_snapshot_ready = false;

// Last mode seen in a valid FD snapshot.
static bool cgroup_ebpfgo_fd_errors_current = false;

typedef struct {
    pid_t pid;
    const struct cgroup *cg;
    uint64_t ct;
    uint64_t last_seen;
    uint32_t fd_update_every_s;
    uint64_t rate_until;
    long long open_call;
    long long close_call;
    long long open_err;
    long long close_err;
} cgroup_ebpfgo_fd_pid_token_t;

static cgroup_ebpfgo_fd_pid_token_t *cgroup_ebpfgo_fd_pid_tokens;
static size_t cgroup_ebpfgo_fd_pid_tokens_count;
static size_t cgroup_ebpfgo_fd_pid_tokens_capacity;
static uint64_t cgroup_ebpfgo_fd_generation;

static size_t cgroup_ebpfgo_fd_token_index(pid_t pid, const struct cgroup *cg, bool *found)
{
    size_t left = 0;
    size_t right = cgroup_ebpfgo_fd_pid_tokens_count;
    while (left < right) {
        size_t mid = left + (right - left) / 2;
        if (cgroup_ebpfgo_fd_pid_tokens[mid].pid < pid ||
            (cgroup_ebpfgo_fd_pid_tokens[mid].pid == pid &&
             (uintptr_t)cgroup_ebpfgo_fd_pid_tokens[mid].cg < (uintptr_t)cg))
            left = mid + 1;
        else
            right = mid;
    }
    *found = left < cgroup_ebpfgo_fd_pid_tokens_count &&
             cgroup_ebpfgo_fd_pid_tokens[left].pid == pid &&
             cgroup_ebpfgo_fd_pid_tokens[left].cg == cg;
    return left;
}

static cgroup_ebpfgo_fd_pid_token_t *cgroup_ebpfgo_fd_consumed_token(
    pid_t pid, const struct cgroup *cg, uint32_t fd_update_every_s, bool has_sample)
{
    bool found;
    size_t index = cgroup_ebpfgo_fd_token_index(pid, cg, &found);
    if (!found) {
        if (!has_sample)
            return NULL;

        if (cgroup_ebpfgo_fd_pid_tokens_count == cgroup_ebpfgo_fd_pid_tokens_capacity) {
            size_t capacity = cgroup_ebpfgo_fd_pid_tokens_capacity ? cgroup_ebpfgo_fd_pid_tokens_capacity * 2 : 16;
            cgroup_ebpfgo_fd_pid_tokens = reallocz(cgroup_ebpfgo_fd_pid_tokens,
                                                   capacity * sizeof(*cgroup_ebpfgo_fd_pid_tokens));
            cgroup_ebpfgo_fd_pid_tokens_capacity = capacity;
        }
        memmove(&cgroup_ebpfgo_fd_pid_tokens[index + 1], &cgroup_ebpfgo_fd_pid_tokens[index],
                (cgroup_ebpfgo_fd_pid_tokens_count - index) * sizeof(*cgroup_ebpfgo_fd_pid_tokens));
        cgroup_ebpfgo_fd_pid_tokens[index] = (cgroup_ebpfgo_fd_pid_token_t){.pid = pid, .cg = cg};
        cgroup_ebpfgo_fd_pid_tokens_count++;
    }
    cgroup_ebpfgo_fd_pid_tokens[index].last_seen = cgroup_ebpfgo_fd_generation;
    if (has_sample)
        cgroup_ebpfgo_fd_pid_tokens[index].fd_update_every_s = fd_update_every_s;
    return &cgroup_ebpfgo_fd_pid_tokens[index];
}

static void cgroup_ebpfgo_fd_prune_tokens(void)
{
    size_t write = 0;
    for (size_t read = 0; read < cgroup_ebpfgo_fd_pid_tokens_count; read++) {
        if (cgroup_ebpfgo_fd_token_expired(
                cgroup_ebpfgo_fd_pid_tokens[read].last_seen,
                cgroup_ebpfgo_fd_generation,
                cgroup_ebpfgo_fd_pid_tokens[read].fd_update_every_s,
                cgroup_update_every > 0 ? (uint32_t)cgroup_update_every : 1))
            continue;
        cgroup_ebpfgo_fd_pid_tokens[write++] = cgroup_ebpfgo_fd_pid_tokens[read];
    }
    cgroup_ebpfgo_fd_pid_tokens_count = write;
}

void cgroup_ebpfgo_fd_set_snapshot_ready(bool ready, bool errors)
{
    cgroup_ebpfgo_fd_snapshot_ready = ready;
    if (!ready || errors == cgroup_ebpfgo_fd_errors_current)
        return;

    cgroup_ebpfgo_fd_errors_current = errors;
    if (!errors) {
        // Clear held error rates even for PIDs missing from this snapshot.
        for (size_t i = 0; i < cgroup_ebpfgo_fd_pid_tokens_count; i++) {
            cgroup_ebpfgo_fd_pid_tokens[i].open_err = 0;
            cgroup_ebpfgo_fd_pid_tokens[i].close_err = 0;
        }
    }
}

/* Sums this interval's file-descriptor activity for one cgroup.
 *
 * The SHM row already carries per-interval deltas — struct ebpf_publish_fd_stat
 * has a single counter set with no curr/prev pair — so unlike the cachestat and
 * dcstat consumers there is nothing to diff here.  cgroups.plugin ticks faster
 * than the Go publisher, so a PID only contributes when its ct is newer than the
 * token this cgroup consumed for that PID; without that gate the same delta would
 * be counted once per tick until the next publish. */
static void cgroup_ebpfgo_fd_sum_pids(struct cgroup *cg)
{
    cg->fd.open_call = 0;
    cg->fd.close_call = 0;
    cg->fd.open_err = 0;
    cg->fd.close_err = 0;

    /* Keep the consumed ct when the cgroup momentarily has no PIDs (an empty or
     * unreadable cgroup.procs).  Resetting it would make the next tick treat
     * every row as unconsumed and replay the last interval, spiking the charts. */
    if (!cg->ebpf_pids_count)
        return;

    long long open_call = 0;
    long long close_call = 0;
    long long open_err = 0;
    long long close_err = 0;
    uint32_t chart_every = cgroup_update_every > 0 ? (uint32_t)cgroup_update_every : 1;

    for (size_t i = 0; i < cg->ebpf_pids_count; i++) {
        pid_t pid = cg->ebpf_pids[i];

        const struct ebpf_pid_stat *item = cgroup_ebpfgo_shared_memory_lookup(pid);
        const struct ebpf_publish_fd_stat *fd = item ? &item->fd : NULL;
        const bool has_sample = fd && fd->ct;
        uint32_t update_every_s = has_sample ? fd->fd_update_every_s : 0;
        if (!update_every_s)
            update_every_s = chart_every;

        // Keep a consumed token while the PID is still a member, even if the
        // FD row is temporarily missing from a shared-memory snapshot.
        cgroup_ebpfgo_fd_pid_token_t *token = cgroup_ebpfgo_fd_consumed_token(pid, cg, update_every_s, has_sample);
        if (!has_sample)
            continue;

        if (fd->ct > token->ct) {
            token->open_call = cgroup_ebpfgo_fd_normalize_rate(fd->open_call, update_every_s);
            token->close_call = cgroup_ebpfgo_fd_normalize_rate(fd->close_call, update_every_s);
            if (cgroup_ebpfgo_fd_errors_current) {
                token->open_err = cgroup_ebpfgo_fd_normalize_rate(fd->open_err, update_every_s);
                token->close_err = cgroup_ebpfgo_fd_normalize_rate(fd->close_err, update_every_s);
            }
            uint64_t hold_generations = ((uint64_t)update_every_s + chart_every - 1) / chart_every;
            token->rate_until = cgroup_ebpfgo_fd_generation + hold_generations - 1;
            token->ct = fd->ct;
        }

        if (cgroup_ebpfgo_fd_generation <= token->rate_until) {
            open_call = cgroup_ebpfgo_fd_add_rate(open_call, token->open_call);
            close_call = cgroup_ebpfgo_fd_add_rate(close_call, token->close_call);
            open_err = cgroup_ebpfgo_fd_add_rate(open_err, token->open_err);
            close_err = cgroup_ebpfgo_fd_add_rate(close_err, token->close_err);
        }
    }

    cg->fd.open_call = open_call;
    cg->fd.close_call = close_call;
    cg->fd.open_err = open_err;
    cg->fd.close_err = close_err;
}

void cgroup_ebpfgo_fd_update_locked(void)
{
    cgroup_ebpfgo_fd_generation++;
    for (struct cgroup *cg = cgroup_root; cg; cg = cg->next) {
        if (!cgroup_ebpfgo_fd_errors_current) {
            if (cg->st_fd_open_error) {
                rrdset_is_obsolete___safe_from_collector_thread(cg->st_fd_open_error);
                cg->st_fd_open_error = NULL;
            }
            if (cg->st_fd_close_error) {
                rrdset_is_obsolete___safe_from_collector_thread(cg->st_fd_close_error);
                cg->st_fd_close_error = NULL;
            }
        }

        if (unlikely(!cg->enabled || cg->pending_renames))
            continue;

        cgroup_ebpfgo_fd_sum_pids(cg);
    }
    cgroup_ebpfgo_fd_prune_tokens();
}

void cgroup_ebpfgo_fd_update_charts(struct cgroup *cg)
{
    if (!cg)
        return;

    if (!cg->enabled || cg->pending_renames)
        return;

    if (unlikely(!cgroup_ebpfgo_fd_snapshot_ready))
        return;

    /* Charts are created for every live cgroup while fd is publishing —
     * deliberately NOT conditioned on this cgroup having file-descriptor data,
     * matching the C module this replaced, which created them for every cgroup it
     * had refreshed that cycle and never tested the values:
     *     if (!(ect->flags & NETDATA_EBPF_CGROUP_HAS_FD_CHART) && ect->updated)
     *         ebpf_create_specific_fd_charts(ect->name, em);
     *
     * A values-based guard (the one cgroup_ebpfgo_cachestat.c keeps) would hide
     * these charts on any quiet interval, because every published value is a
     * per-interval delta and therefore 0 while the cgroup is idle.  Do not
     * "unify" the two: fd follows the C module it replaced, as dcstat does. */

    const bool is_service = is_cgroup_systemd_service(cg);
    const char *open_context = is_service ? "systemd.service.fd_open" : "cgroup.fd_open";
    const char *open_err_context = is_service ? "systemd.service.fd_open_error" : "cgroup.fd_open_error";
    const char *close_context = is_service ? "systemd.service.fd_close" : "cgroup.fd_close";
    const char *close_err_context = is_service ? "systemd.service.fd_close_error" : "cgroup.fd_close_error";
    const int prio = (is_service ? NETDATA_CHART_PRIO_CGROUPS_SYSTEMD : NETDATA_CHART_PRIO_CGROUPS_CONTAINERS) + 5400;

    const collected_number divisor = CGROUP_EBPFGO_FD_RATE_SCALE;

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_fd_open,
        "fd_open",
        "Number of open files",
        "file_access",
        open_context,
        "calls",
        "calls/s",
        prio,
        divisor,
        (collected_number)cg->fd.open_call);

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_fd_close,
        "fd_close",
        "Files closed",
        "file_access",
        close_context,
        "calls",
        "calls/s",
        prio + 2,
        divisor,
        (collected_number)cg->fd.close_call);

    if (!cgroup_ebpfgo_fd_errors_current)
        return;

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_fd_open_error,
        "fd_open_error",
        "Fails to open files",
        "file_access",
        open_err_context,
        "calls",
        "calls/s",
        prio + 1,
        divisor,
        (collected_number)cg->fd.open_err);

    cgroup_ebpfgo_update_single_chart(
        cg,
        &cg->st_fd_close_error,
        "fd_close_error",
        "Fails to close files",
        "file_access",
        close_err_context,
        "calls",
        "calls/s",
        prio + 3,
        divisor,
        (collected_number)cg->fd.close_err);
}

#endif
