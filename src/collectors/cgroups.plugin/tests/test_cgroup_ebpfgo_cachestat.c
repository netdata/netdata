// SPDX-License-Identifier: GPL-3.0-or-later

#include "../cgroup-internals.h"
#include "../cgroup_ebpfgo_shared_memory.h"

static struct cgroup source;
static struct cgroup destination;
struct cgroup *cgroup_root = &source;
int cgroup_update_every = 2;
int cgroup_use_unified_cgroups;
char *cgroup_cpuacct_base, *cgroup_cpuset_base, *cgroup_blkio_base, *cgroup_memory_base, *cgroup_unified_base;

enum { STAYS_IN_SOURCE, MOVES, STAYS_IN_DESTINATION };
static struct ebpf_pid_stat rows[] = {
    [STAYS_IN_SOURCE] = {.pid = 42},
    [MOVES] = {.pid = 43},
    [STAYS_IN_DESTINATION] = {.pid = 44},
};
static bool refresh_ok = true;
static uint32_t flags = EBPFGO_SHM_FLAG_CACHESTAT;

bool cgroup_ebpfgo_shared_memory_refresh(void)
{
    return refresh_ok;
}

uint32_t cgroup_ebpfgo_shared_memory_flags(void)
{
    return flags;
}

const struct ebpf_pid_stat *cgroup_ebpfgo_shared_memory_lookup(pid_t pid)
{
    for (size_t i = 0; i < _countof(rows); i++) {
        if (rows[i].pid == pid)
            return &rows[i];
    }
    return NULL;
}

static const char *chart_ids[] = {"cachestat_ratio", "cachestat_dirties", "cachestat_hits", "cachestat_misses"};
struct chart_sink {
    RRDSET chart;
    unsigned updates;
    collected_number value;
};
static struct chart_sink charts[2][_countof(chart_ids)];

void cgroup_ebpfgo_update_single_chart(
    struct cgroup *cg, RRDSET **chart_ptr, const char *chart_id, const char *title __maybe_unused,
    const char *family __maybe_unused, const char *context __maybe_unused, const char *dimension __maybe_unused,
    const char *units __maybe_unused, int priority __maybe_unused, collected_number divisor, collected_number value)
{
    size_t index = 0;
    while (index < _countof(chart_ids) && strcmp(chart_id, chart_ids[index]))
        index++;
    if (index == _countof(chart_ids) || divisor != (index ? cgroup_update_every : 1))
        abort();

    struct chart_sink *sink = &charts[cg == &destination][index];
    if (!*chart_ptr && !sink->updates)
        *chart_ptr = &sink->chart;
    if (*chart_ptr != &sink->chart)
        abort();
    sink->updates++;
    sink->value = value;
}

static void publish(struct ebpf_pid_stat *row, uint64_t stamp, uint32_t hits, uint32_t misses, uint32_t dirty)
{
    struct ebpf_publish_cachestat *sample = &row->cachestat;
    sample->ct = stamp;
    sample->hit = hits;
    sample->miss = misses;
    sample->dirty = dirty;
    sample->ratio = hits + misses ? 100 * hits / (hits + misses) : 100;
    sample->prev = sample->current;
    sample->current.mark_page_accessed += hits + misses + dirty;
    sample->current.add_to_page_cache_lru += misses;
    sample->current.mark_buffer_dirty += dirty;
}

static void collect(void)
{
    bool ready = cgroup_ebpfgo_cachestat_refresh() &&
                 (cgroup_ebpfgo_shared_memory_flags() & EBPFGO_SHM_FLAG_CACHESTAT);
    cgroup_ebpfgo_cachestat_set_snapshot_ready(ready);
    if (ready)
        cgroup_ebpfgo_cachestat_update_locked();
    cgroup_ebpfgo_cachestat_update_charts(&source);
    cgroup_ebpfgo_cachestat_update_charts(&destination);
}

static int expect_sample(
    const char *phase, bool moved_to, unsigned updates,
    collected_number ratio, collected_number dirty, collected_number hits, collected_number misses)
{
    const collected_number expected[] = {ratio, dirty, hits, misses};
    int failed = 0;
    for (size_t i = 0; i < _countof(chart_ids); i++) {
        const struct chart_sink *chart = &charts[moved_to][i];
        if (chart->updates == updates && chart->value == expected[i])
            continue;
        fprintf(stderr, "%s, %s %s: got %u updates and %lld, expected %u updates and %lld\n",
                phase, moved_to ? "destination" : "source", chart_ids[i],
                chart->updates, (long long)chart->value, updates, (long long)expected[i]);
        failed = 1;
    }
    return failed;
}

static int expect_idle(const char *phase, unsigned updates)
{
    int failed = expect_sample(phase, false, updates, 100, 0, 0, 0);
    return failed | expect_sample(phase, true, updates, 100, 0, 0, 0);
}

int main(void)
{
    pid_t source_pids[] = {rows[STAYS_IN_SOURCE].pid, rows[MOVES].pid, rows[MOVES].pid};
    pid_t destination_pids[] = {rows[STAYS_IN_DESTINATION].pid, rows[MOVES].pid};
    source = (struct cgroup){
        .enabled = true, .ebpf_pids = source_pids, .ebpf_pids_count = 2, .next = &destination,
    };
    destination = (struct cgroup){
        .enabled = true, .ebpf_pids = destination_pids, .ebpf_pids_count = 1,
    };

    publish(&rows[STAYS_IN_SOURCE], 99, 0, 0, 0);
    publish(&rows[MOVES], 99, 0, 0, 0);
    publish(&rows[STAYS_IN_DESTINATION], 98, 0, 0, 0);
    collect();
    int failed = expect_sample("before activity", false, 0, 0, 0, 0, 0);
    failed |= expect_sample("before activity", true, 0, 0, 0, 0, 0);

    rows[MOVES].cachestat.current.account_page_dirtied = UINT32_MAX - 1;
    publish(&rows[STAYS_IN_SOURCE], 100, 9, 1, 1);
    publish(&rows[MOVES], 100, 10, 81, 2);
    publish(&rows[STAYS_IN_DESTINATION], 99, 4, 1, 0);
    collect();
    failed |= expect_sample("first activity", false, 1, 18, 3, 19, 82);
    failed |= expect_sample("first activity", true, 1, 80, 0, 4, 1);

    collect();
    failed |= expect_idle("repeated snapshot", 2);

    // The shipped producer can leave the timestamp fixed while the counter endpoints advance.
    publish(&rows[STAYS_IN_SOURCE], 100, 1, 4, 0);
    collect();
    failed |= expect_sample("same timestamp with changed counters", false, 3, 20, 0, 1, 4);
    failed |= expect_sample("same timestamp with changed counters", true, 3, 100, 0, 0, 0);

    publish(&rows[STAYS_IN_SOURCE], 120, 3, 1, 0);
    collect();
    failed |= expect_sample("peer advances its timestamp", false, 4, 75, 0, 3, 1);
    failed |= expect_sample("peer advances its timestamp", true, 4, 100, 0, 0, 0);

    // The mover publishes the same deltas again with new endpoints and its own fixed timestamp.
    publish(&rows[MOVES], 100, 10, 81, 2);
    collect();
    failed |= expect_sample("same deltas with new endpoints", false, 5, 10, 2, 10, 81);
    failed |= expect_sample("same deltas with new endpoints", true, 5, 100, 0, 0, 0);

    source.ebpf_pids_count = 0;
    destination.ebpf_pids_count = _countof(destination_pids);
    collect();
    failed |= expect_idle("idle move empties source", 6);

    source.ebpf_pids_count = 2;
    destination.ebpf_pids_count = 1;
    collect();
    failed |= expect_idle("idle return to emptied source", 7);

    source.ebpf_pids_count = 1;
    destination.ebpf_pids_count = _countof(destination_pids);
    publish(&rows[STAYS_IN_SOURCE], 120, 6, 4, 1);
    publish(&rows[MOVES], 100, 10, 3, 2);
    // The writer clamps this wrapped correction to zero and publishes three misses.
    rows[MOVES].cachestat.current.account_page_dirtied = 0;
    publish(&rows[STAYS_IN_DESTINATION], 99, 4, 3, 0);
    collect();
    failed |= expect_sample("new interval at new owner", false, 8, 60, 1, 6, 4);
    failed |= expect_sample("new interval at new owner", true, 8, 70, 2, 14, 6);

    collect();
    failed |= expect_idle("repeated snapshot after PID move", 9);

    // Membership can contain duplicate entries and temporarily show the PID in both groups.
    source.ebpf_pids_count = _countof(source_pids);
    publish(&rows[MOVES], 100, 5, 2, 1);
    collect();
    failed |= expect_sample("duplicate and overlapping membership", false, 10, 71, 1, 5, 2);
    failed |= expect_sample("duplicate and overlapping membership", true, 10, 100, 0, 0, 0);

    refresh_ok = false;
    collect();
    failed |= expect_sample("failed refresh leaves charts untouched", false, 10, 71, 1, 5, 2);
    failed |= expect_sample("failed refresh leaves charts untouched", true, 10, 100, 0, 0, 0);

    refresh_ok = true;
    collect();
    failed |= expect_idle("same snapshot after failed refresh", 11);

    source.ebpf_pids_count = 1;
    destination.ebpf_pids_count = 1;
    collect();
    failed |= expect_idle("consumed interval outside monitored membership", 12);

    destination.ebpf_pids_count = _countof(destination_pids);
    collect();
    failed |= expect_idle("consumed interval enters monitored membership", 13);

    destination.ebpf_pids_count = 1;
    publish(&rows[MOVES], 100, 3, 1, 1);
    collect();
    failed |= expect_idle("new interval outside monitored membership", 14);
    collect();
    failed |= expect_idle("unclaimed interval remains published", 15);

    destination.ebpf_pids_count = _countof(destination_pids);
    collect();
    failed |= expect_sample("unclaimed interval enters monitored membership", false, 16, 100, 0, 0, 0);
    failed |= expect_sample("unclaimed interval enters monitored membership", true, 16, 75, 1, 3, 1);
    collect();
    failed |= expect_idle("unclaimed interval was counted once", 17);

    flags = 0;
    collect();
    failed |= expect_idle("module withdrawn", 17);

    source.ebpf_pids_count = 0;
    destination.ebpf_pids = &destination_pids[1];
    destination.ebpf_pids_count = 1;
    flags = EBPFGO_SHM_FLAG_CACHESTAT;
    collect();
    failed |= expect_sample("module returns", false, 18, 100, 0, 0, 0);
    failed |= expect_sample("module returns", true, 18, 75, 1, 3, 1);
    return failed;
}
