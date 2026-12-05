// SPDX-License-Identifier: GPL-3.0-or-later
// Adapted from netdata/ebpf-co-re v1.8.0.3 src/dc_buffer.bpf.c.

#include "probe.h"

#include "../internal/dcstat/counters.h"

enum dcstat_action {
    DCSTAT_EVENT_REFERENCE,
    DCSTAT_EVENT_SLOW,
    DCSTAT_EVENT_SLOW_MISS,
};

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, RING_SIZE);
} dc_events SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_DCSTAT_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} dcstat_global SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_PID_MAP_MAX_ROWS);
    __type(key, __u32);
    __type(value, __u64[ND_DCSTAT_PID_COUNTERS]);
} dc_pid_counts SEC(".maps");

static __always_inline void count_pid_lookup(__u32 outcome)
{
    __u64 empty[ND_DCSTAT_PID_COUNTERS];
    __u64 *counts = pid_counters(&dc_pid_counts, empty, sizeof(empty));
    if (counts)
        __sync_fetch_and_add(&counts[outcome], 1);
}

static __always_inline int count_slow_lookup(const struct pt_regs *ctx)
{
    // A non-null dentry can have a zero low word on a 64-bit kernel.
    int miss = probe_return_value(ctx) == 0;
    count_event(&dcstat_global, ND_DCSTAT_SLOW);
    if (miss)
        count_event(&dcstat_global, ND_DCSTAT_MISS);
    return miss;
}

static __always_inline void emit_lookup(enum dcstat_action action)
{
    if (!emit_pid_event(&dc_events, action, 0))
        count_event(&dcstat_global, ND_DCSTAT_RING_DROPS);
}

// The host-only programs reference only dcstat_global.
SEC("kprobe")
int dc_host_fast(struct pt_regs *ctx)
{
    count_event(&dcstat_global, ND_DCSTAT_REFERENCE);
    return 0;
}

SEC("kretprobe")
int dc_host_slow(struct pt_regs *ctx)
{
    count_slow_lookup(ctx);
    return 0;
}

SEC("kprobe/lookup_fast")
int netdata_lookup_fast(struct pt_regs *ctx)
{
    count_event(&dcstat_global, ND_DCSTAT_REFERENCE);
    emit_lookup(DCSTAT_EVENT_REFERENCE);
    return 0;
}

SEC("kretprobe/d_lookup")
int netdata_d_lookup(struct pt_regs *ctx)
{
    int miss = count_slow_lookup(ctx);
    emit_lookup(miss ? DCSTAT_EVENT_SLOW_MISS : DCSTAT_EVENT_SLOW);
    return 0;
}

SEC("kprobe")
int dc_map_fast(struct pt_regs *ctx)
{
    count_event(&dcstat_global, ND_DCSTAT_REFERENCE);
    count_pid_lookup(ND_DCSTAT_PID_REFERENCE);
    return 0;
}

SEC("kretprobe")
int dc_map_slow(struct pt_regs *ctx)
{
    int miss = count_slow_lookup(ctx);
    count_pid_lookup(miss ? ND_DCSTAT_PID_MISS : ND_DCSTAT_PID_SLOW_HIT);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
