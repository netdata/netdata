// SPDX-License-Identifier: GPL-3.0-or-later
// Host counters follow netdata/ebpf-co-re v1.8.0.3 src/cachestat.bpf.c.
// Each BPF entry point supplies should_count_dirtied_page().

#include "../internal/cachestat/counters.h"

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_CACHESTAT_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} cstat_global SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_PID_MAP_MAX_ROWS);
    __type(key, __u32);
    __type(value, __u64[ND_CACHESTAT_COUNTERS]);
} cstat_pid_map SEC(".maps");

static __always_inline void count_pid_event(__u32 key)
{
    count_event(&cstat_global, key);

    __u64 empty[ND_CACHESTAT_COUNTERS];
    __u64 *counts = pid_counters(&cstat_pid_map, empty, sizeof(empty));
    if (counts)
        __sync_fetch_and_add(&counts[key], 1);
}

// Host-only programs reference only cstat_global.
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
    if (should_count_dirtied_page(ctx))
        count_event(&cstat_global, ND_CACHESTAT_ACCOUNT_DIRTIED);
    return 0;
}

SEC("kprobe")
int cstat_buffer(struct pt_regs *ctx)
{
    count_event(&cstat_global, ND_CACHESTAT_BUFFER_DIRTY);
    return 0;
}

SEC("kprobe")
int cstat_map_add(struct pt_regs *ctx)
{
    count_pid_event(ND_CACHESTAT_ADDED);
    return 0;
}

SEC("kprobe")
int cstat_map_access(struct pt_regs *ctx)
{
    count_pid_event(ND_CACHESTAT_ACCESSED);
    return 0;
}

SEC("kprobe")
int cstat_map_dirtied(struct pt_regs *ctx)
{
    if (should_count_dirtied_page(ctx))
        count_pid_event(ND_CACHESTAT_ACCOUNT_DIRTIED);
    return 0;
}

SEC("kprobe")
int cstat_map_buffer(struct pt_regs *ctx)
{
    count_pid_event(ND_CACHESTAT_BUFFER_DIRTY);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
