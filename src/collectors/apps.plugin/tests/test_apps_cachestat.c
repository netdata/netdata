// SPDX-License-Identifier: GPL-3.0-or-later

#include "../apps_plugin.h"
#include "../../collectors-ipc/ebpfgo_shared_memory.h"

static struct target app;
static struct pid_stat process = {.pid = 42, .updated = true, .target = &app};
static const struct ebpf_pid_stat *published_row;
struct target *apps_groups_root_target = &app;
bool enable_users_charts, enable_groups_charts;

struct pid_stat *root_of_pids(void)
{
    return &process;
}

bool netdata_ebpfgo_shared_pid_memory_refresh(
    netdata_ebpfgo_shared_pid_memory_t *ctx __maybe_unused,
    const char *shm_name __maybe_unused, const char *sem_name __maybe_unused)
{
    return true;
}

uint32_t netdata_ebpfgo_shared_pid_memory_flags(const netdata_ebpfgo_shared_pid_memory_t *ctx __maybe_unused)
{
    return EBPFGO_SHM_FLAG_CACHESTAT | EBPFGO_SHM_FLAG_DCSTAT;
}

const struct ebpf_pid_stat *netdata_ebpfgo_shared_pid_memory_lookup(
    const netdata_ebpfgo_shared_pid_memory_t *ctx __maybe_unused, pid_t pid)
{
    return pid == process.pid ? published_row : NULL;
}

static void collect(const struct ebpf_pid_stat *row)
{
    published_row = row;
    apps_ebpf_shared_memory_refresh();
    apps_ebpf_sync_pid_stat(&process);
    apps_ebpf_accumulate_cachestat();
}

#define CHECK(condition) do { if (!(condition)) { \
    fprintf(stderr, "%s:%d: %s\n", __func__, __LINE__, #condition); return 1; \
} } while (0)

int main(void)
{
    struct ebpf_pid_stat row = {.pid = process.pid, .cachestat = {.ct = 100}};
    struct ebpf_cachestat *current = &row.cachestat.current;
    const struct ebpf_pid_stat peer_only = {.pid = process.pid, .dc.ct = 1};

    // The base probe stamps the map entry once. The shipped writer sends interval
    // deltas and cumulative counters, and periodically omits the PID for one poll.
    collect(&row);
    collect(NULL);
    row.cachestat.hit = 15;
    row.cachestat.miss = 3;
    row.cachestat.dirty = 2;
    for (int interval = 1; interval <= 3; interval++) {
        row.cachestat.prev = *current;
        current->mark_page_accessed += 20;
        current->mark_buffer_dirty += 2;
        current->add_to_page_cache_lru += 5;
        current->account_page_dirtied += 2;
        collect(&row);
        CHECK(app.cachestat.hit == 15 * interval);
        CHECK(app.cachestat.miss == 3 * interval);
        CHECK(app.cachestat.dirty == 2 * interval);

        collect(&row);
        collect(NULL);
        collect(&peer_only);
        collect(&row);
        CHECK(app.cachestat.hit == 15 * interval);
        CHECK(app.cachestat.miss == 3 * interval);
        CHECK(app.cachestat.dirty == 2 * interval);
        collect(NULL);
    }

    // The dirty-page delta comes from mark_buffer_dirty alone.
    row.cachestat.prev = *current;
    current->mark_buffer_dirty += 2;
    row.cachestat.hit = row.cachestat.miss = 0;
    collect(&row);
    CHECK(app.cachestat.hit == 45 && app.cachestat.miss == 9 && app.cachestat.dirty == 8);

    // If the reader missed a counter wrap or reset, the same cumulative total
    // can recur with a different previous sample and a real dirty-page delta.
    row.cachestat.prev.mark_buffer_dirty = 3;
    row.cachestat.dirty = 5;
    collect(&row);
    collect(&row);
    CHECK(app.cachestat.dirty == 13);

    // A replacement map can reach the same counters under a different timestamp.
    row.cachestat.ct++;
    collect(&row);
    collect(&row);
    CHECK(app.cachestat.hit == 45 && app.cachestat.miss == 9 && app.cachestat.dirty == 18);
    return 0;
}
