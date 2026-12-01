// SPDX-License-Identifier: GPL-3.0-or-later
// Adapted from netdata/ebpf-co-re v1.8.0.3 src/dc_buffer.bpf.c.

#include "probe.h"

// dcstat_global keys in reader_libbpf.h and PID actions in reader.go.
enum dcstat_counter {
    DCSTAT_REFERENCE,
    DCSTAT_SLOW,
    DCSTAT_MISS,
    DCSTAT_COUNTERS,
};

enum dcstat_action {
    DCSTAT_EVENT_REFERENCE,
    DCSTAT_EVENT_SLOW,
    DCSTAT_EVENT_SLOW_MISS,
};

enum {
    BPF_MAP_TYPE_HASH = 1,
    BPF_NOEXIST = 1,
    DCSTAT_PID_MAX_ROWS = 32768,
};

struct dcstat_pid_counters {
    __u64 reference;
    __u64 slow_hit;
    __u64 miss;
};

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, RING_SIZE);
} dc_events SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, DCSTAT_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} dcstat_global SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, DCSTAT_PID_MAX_ROWS);
    __type(key, __u32);
    __type(value, struct dcstat_pid_counters);
} dc_pid_counts SEC(".maps");

static __always_inline void count_pid_lookup(enum dcstat_action action)
{
    __u32 tgid = (__u32)(bpf_get_current_pid_tgid() >> 32);
    if (!tgid)
        return;

    struct dcstat_pid_counters *counts = bpf_map_lookup_elem(&dc_pid_counts, &tgid);
    if (!counts) {
        struct dcstat_pid_counters empty = {};
        bpf_map_update_elem(&dc_pid_counts, &tgid, &empty, BPF_NOEXIST);
        // A concurrent thread may have created the slot first.
        counts = bpf_map_lookup_elem(&dc_pid_counts, &tgid);
        if (!counts)
            return;
    }

    // Keep slow hits and misses disjoint so a snapshot reads each lookup once.
    if (action == DCSTAT_EVENT_REFERENCE)
        __sync_fetch_and_add(&counts->reference, 1);
    else if (action == DCSTAT_EVENT_SLOW_MISS)
        __sync_fetch_and_add(&counts->miss, 1);
    else
        __sync_fetch_and_add(&counts->slow_hit, 1);
}

static __always_inline int count_slow_lookup(const struct pt_regs *ctx)
{
    // A non-null dentry can have a zero low word on a 64-bit kernel.
    int miss = probe_return_value(ctx) == 0;
    count_event(&dcstat_global, DCSTAT_SLOW);
    if (miss)
        count_event(&dcstat_global, DCSTAT_MISS);
    return miss;
}

// The host-only programs reference only dcstat_global.
SEC("kprobe")
int dc_host_fast(struct pt_regs *ctx)
{
    count_event(&dcstat_global, DCSTAT_REFERENCE);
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
    count_event(&dcstat_global, DCSTAT_REFERENCE);
    emit_pid_event(&dc_events, DCSTAT_EVENT_REFERENCE, 0);
    return 0;
}

SEC("kretprobe/d_lookup")
int netdata_d_lookup(struct pt_regs *ctx)
{
    int miss = count_slow_lookup(ctx);
    emit_pid_event(&dc_events, miss ? DCSTAT_EVENT_SLOW_MISS : DCSTAT_EVENT_SLOW, 0);
    return 0;
}

SEC("kprobe")
int dc_map_fast(struct pt_regs *ctx)
{
    count_event(&dcstat_global, DCSTAT_REFERENCE);
    count_pid_lookup(DCSTAT_EVENT_REFERENCE);
    return 0;
}

SEC("kretprobe")
int dc_map_slow(struct pt_regs *ctx)
{
    int miss = count_slow_lookup(ctx);
    count_pid_lookup(miss ? DCSTAT_EVENT_SLOW_MISS : DCSTAT_EVENT_SLOW);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
