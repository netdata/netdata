// SPDX-License-Identifier: GPL-3.0-or-later
// Host counters follow netdata/ebpf-co-re v1.8.0.3 src/cachestat.bpf.c.

#include "probe.h"
#include "../internal/cachestat/counters.h"

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_CACHESTAT_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} cstat_global SEC(".maps");

SEC("kprobe")
int cstat_add(struct pt_regs *ctx)
{
    count_event(&cstat_global, ND_CACHESTAT_ADDED);
    return 0;
}

SEC("kprobe")
int cstat_access(struct pt_regs *ctx)
{
    count_event(&cstat_global, ND_CACHESTAT_ACCESSED);
    return 0;
}

SEC("kprobe")
int cstat_dirtied(struct pt_regs *ctx)
{
    count_event(&cstat_global, ND_CACHESTAT_ACCOUNT_DIRTIED);
    return 0;
}

SEC("kprobe")
int cstat_buffer(struct pt_regs *ctx)
{
    count_event(&cstat_global, ND_CACHESTAT_BUFFER_DIRTY);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
