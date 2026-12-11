// SPDX-License-Identifier: GPL-3.0-or-later

#include "../cgroup-internals.h"
#include "../cgroup_ebpfgo_shared_memory.h"

static struct cgroup source;
static struct cgroup destination;
struct cgroup *cgroup_root = &source;

static struct ebpf_pid_stat mover = {.pid = 42};
static struct ebpf_pid_stat peer = {.pid = 43};

const struct ebpf_pid_stat *cgroup_ebpfgo_shared_memory_lookup(pid_t pid)
{
    if (pid == mover.pid)
        return &mover;
    if (pid == peer.pid)
        return &peer;
    return NULL;
}

static const char *chart_ids[] = {"dc_hit_ratio", "dc_reference", "dc_not_cache", "dc_not_found"};
static unsigned tick;
static struct {
    unsigned tick;
    collected_number value;
} charts[2][_countof(chart_ids)];

void cgroup_ebpfgo_update_single_chart(
    struct cgroup *cg, RRDSET **chart_ptr __maybe_unused, const char *chart_id, const char *title __maybe_unused,
    const char *family __maybe_unused, const char *context __maybe_unused, const char *dimension __maybe_unused,
    const char *units __maybe_unused, int priority __maybe_unused, collected_number divisor, collected_number value)
{
    for (size_t i = 0; i < _countof(chart_ids); i++) {
        if (strcmp(chart_id, chart_ids[i]))
            continue;
        size_t group = cg == &destination;
        if (divisor != 1 || charts[group][i].tick == tick)
            abort();
        charts[group][i].tick = tick;
        charts[group][i].value = value;
        return;
    }
    abort();
}

static void publish(struct ebpf_pid_stat *row, uint64_t stamp, uint64_t reference, uint64_t slow, uint64_t miss)
{
    row->dc.ct = stamp;
    row->dc.prev = row->dc.curr;
    row->dc.curr.cache_access += reference;
    row->dc.curr.file_system += slow;
    row->dc.curr.not_found += miss;
}

// A valid dcstat snapshot is required for aggregation and chart updates in the cgroup worker.
static void collect(bool ready)
{
    tick++;
    cgroup_ebpfgo_dcstat_set_snapshot_ready(ready);
    if (ready)
        cgroup_ebpfgo_dcstat_update_locked();
    cgroup_ebpfgo_dcstat_update_charts(&source);
    cgroup_ebpfgo_dcstat_update_charts(&destination);
}

static int expect_sample(
    const char *phase, bool in_destination,
    collected_number ratio, collected_number reference, collected_number slow, collected_number miss)
{
    const collected_number expected[] = {ratio, reference, slow, miss};
    int failed = 0;
    for (size_t i = 0; i < _countof(chart_ids); i++) {
        if (charts[in_destination][i].tick != tick) {
            fprintf(stderr, "%s, %s %s: no value published\n",
                    phase, in_destination ? "destination" : "source", chart_ids[i]);
            failed = 1;
        } else if (charts[in_destination][i].value != expected[i]) {
            fprintf(stderr, "%s, %s %s: got %lld, expected %lld\n",
                    phase, in_destination ? "destination" : "source", chart_ids[i],
                    (long long)charts[in_destination][i].value, (long long)expected[i]);
            failed = 1;
        }
    }
    return failed;
}

static int expect_idle(const char *phase)
{
    int failed = expect_sample(phase, false, 0, 0, 0, 0);
    return failed | expect_sample(phase, true, 0, 0, 0, 0);
}

int main(void)
{
    pid_t source_pids[] = {mover.pid, mover.pid, peer.pid};
    pid_t destination_pids[] = {mover.pid};
    source = (struct cgroup){.enabled = true, .ebpf_pids = source_pids, .ebpf_pids_count = 1, .next = &destination};
    destination = (struct cgroup){.enabled = true, .ebpf_pids = destination_pids};

    publish(&mover, 100, 10, 4, 2);
    collect(true);
    int failed = expect_sample("first interval", false, 80, 10, 4, 2);
    failed |= expect_sample("empty destination", true, 0, 0, 0, 0);

    collect(true);
    failed |= expect_idle("repeated poll");

    source.ebpf_pids_count = 0;
    destination.ebpf_pids_count = 1;
    collect(true);
    failed |= expect_idle("move with unchanged publication");

    source.ebpf_pids_count = 1;
    destination.ebpf_pids_count = 0;
    collect(true);
    failed |= expect_idle("return to emptied source");

    source.ebpf_pids_count = 0;
    destination.ebpf_pids_count = 1;
    publish(&mover, 120, 8, 5, 3);
    collect(true);
    failed |= expect_sample("new interval after move", false, 0, 0, 0, 0);
    failed |= expect_sample("new interval after move", true, 62, 8, 5, 3);

    collect(false);
    for (size_t group = 0; group < _countof(charts); group++) {
        for (size_t i = 0; i < _countof(chart_ids); i++) {
            if (charts[group][i].tick == tick) {
                fprintf(stderr, "missing snapshot updated %s\n", chart_ids[i]);
                failed = 1;
            }
        }
    }
    collect(true);
    failed |= expect_idle("same publication after a refresh miss");

    // Establish a newer timestamp in the source while the peer is still outside monitored membership.
    source.ebpf_pids_count = 2;
    publish(&mover, 140, 6, 3, 1);
    publish(&peer, 130, 4, 3, 1);
    collect(true);
    failed |= expect_sample("duplicate and overlapping membership", false, 83, 6, 3, 1);
    failed |= expect_sample("duplicate and overlapping membership", true, 0, 0, 0, 0);

    source.ebpf_pids_count = _countof(source_pids);
    collect(true);
    failed |= expect_sample("lagging peer enters monitored membership", false, 75, 4, 3, 1);
    failed |= expect_sample("lagging peer enters monitored membership", true, 0, 0, 0, 0);

    source.ebpf_pids_count = 0;
    destination.ebpf_pids_count = 0;
    collect(true);
    failed |= expect_idle("consumed publication outside monitored membership");

    destination.ebpf_pids_count = 1;
    collect(true);
    failed |= expect_idle("consumed publication reenters monitored membership");
    return failed;
}
