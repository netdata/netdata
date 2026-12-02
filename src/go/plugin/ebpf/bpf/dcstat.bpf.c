// SPDX-License-Identifier: GPL-3.0-or-later
// Adapted from netdata/ebpf-co-re v1.8.0.3 src/dc_buffer.bpf.c.

// Libbpf's BPF helpers use these kernel scalar types. Keep this translation
// unit independent of build-host Linux and vmlinux headers.
typedef unsigned short __u16;
typedef unsigned int __u32;
typedef unsigned long long __u64;
typedef int __s32;
typedef long long __s64;
typedef __u16 __be16;
typedef __u32 __be32;
typedef __u32 __wsum;

#include <bpf/bpf_helpers.h>
#include "../internal/pidring/wire.h"

#if defined(__TARGET_ARCH_x86) == defined(__TARGET_ARCH_arm64)
#error "dcstat requires exactly one BPF target: __TARGET_ARCH_x86 or __TARGET_ARCH_arm64"
#endif

struct pt_regs;

#if defined(__TARGET_ARCH_x86)
struct pt_regs {
    unsigned long ax;
} __attribute__((preserve_access_index));

static __always_inline __u64 lookup_return(const struct pt_regs *ctx)
{
    return ctx->ax;
}
#else
// The arm64 kprobe context starts with its user register frame.
struct user_pt_regs {
    __u64 regs[31];
} __attribute__((preserve_access_index));

static __always_inline __u64 lookup_return(const struct pt_regs *ctx)
{
    return ((const struct user_pt_regs *)ctx)->regs[0];
}
#endif

// Map types from the Linux BPF UAPI.
enum {
    BPF_MAP_TYPE_PERCPU_ARRAY = 6,
    BPF_MAP_TYPE_RINGBUF = 27,
};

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
    APPS_ENABLED = 0,
    CONTROLLER_ENTRIES = 6,
    RING_SIZE = 1 << 20,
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
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, CONTROLLER_ENTRIES);
    __type(key, __u32);
    __type(value, __u64);
} dcstat_ctrl SEC(".maps");

static __always_inline void count_lookup(__u32 key)
{
    __u64 *count = bpf_map_lookup_elem(&dcstat_global, &key);
    if (count)
        __sync_fetch_and_add(count, 1);
}

static __always_inline void emit_lookup(unsigned char action)
{
    __u32 key = APPS_ENABLED;
    const __u64 *enabled = bpf_map_lookup_elem(&dcstat_ctrl, &key);
    if (!enabled || !*enabled)
        return;

    struct nd_wire_event *event = bpf_ringbuf_reserve(&dc_events, sizeof(*event), 0);
    if (!event)
        return;

    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __builtin_memset(event, 0, sizeof(*event));
    event->time = bpf_ktime_get_ns();
    event->tid = (__u32)pid_tgid;
    event->tgid = (__u32)(pid_tgid >> 32);
    event->action = action;
    bpf_ringbuf_submit(event, 0);
}

static __always_inline int count_slow_lookup(const struct pt_regs *ctx)
{
    // A non-null dentry can have a zero low word on a 64-bit kernel.
    int miss = lookup_return(ctx) == 0;
    count_lookup(DCSTAT_SLOW);
    if (miss)
        count_lookup(DCSTAT_MISS);
    return miss;
}

// The host-only programs reference only dcstat_global.
SEC("kprobe")
int dc_host_fast(struct pt_regs *ctx)
{
    count_lookup(DCSTAT_REFERENCE);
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
    count_lookup(DCSTAT_REFERENCE);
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

char LICENSE[] SEC("license") = "GPL";
