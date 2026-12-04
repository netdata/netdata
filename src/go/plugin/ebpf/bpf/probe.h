// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PROBE_H
#define NETDATA_GO_EBPF_PROBE_H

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
#include "../internal/pidmap/layout.h"
#include "../internal/pidring/wire.h"

#if defined(__TARGET_ARCH_x86) == defined(__TARGET_ARCH_arm64)
#error "select exactly one BPF target: __TARGET_ARCH_x86 or __TARGET_ARCH_arm64"
#endif

// The verifier permits direct reads of the register frame in a kprobe context.
// CO-RE resolves the offsets from the running kernel's register types.
#if defined(__TARGET_ARCH_x86)
struct pt_regs {
    unsigned long ax;
    unsigned long di;
    unsigned long si;
    unsigned long dx;
    unsigned long cx;
} __attribute__((preserve_access_index));

static __always_inline __u64 probe_return_value(const struct pt_regs *ctx)
{
    return ctx->ax;
}

static __always_inline __u64 probe_first_argument(const struct pt_regs *ctx)
{
    return ctx->di;
}

static __always_inline __u64 probe_second_argument(const struct pt_regs *ctx)
{
    return ctx->si;
}

static __always_inline __u64 probe_third_argument(const struct pt_regs *ctx)
{
    return ctx->dx;
}

static __always_inline __u64 probe_fourth_argument(const struct pt_regs *ctx)
{
    return ctx->cx;
}
#else
struct pt_regs;

// The arm64 register frame begins with user_pt_regs. X0 is shared by the
// first argument and the return value.
struct user_pt_regs {
    __u64 regs[31];
} __attribute__((preserve_access_index));

static __always_inline __u64 probe_return_value(const struct pt_regs *ctx)
{
    return ((const struct user_pt_regs *)ctx)->regs[0];
}

static __always_inline __u64 probe_first_argument(const struct pt_regs *ctx)
{
    return probe_return_value(ctx);
}

static __always_inline __u64 probe_second_argument(const struct pt_regs *ctx)
{
    return ((const struct user_pt_regs *)ctx)->regs[1];
}

static __always_inline __u64 probe_third_argument(const struct pt_regs *ctx)
{
    return ((const struct user_pt_regs *)ctx)->regs[2];
}

static __always_inline __u64 probe_fourth_argument(const struct pt_regs *ctx)
{
    return ((const struct user_pt_regs *)ctx)->regs[3];
}
#endif

// Map types from the Linux BPF UAPI.
enum {
    BPF_MAP_TYPE_HASH = 1,
    BPF_MAP_TYPE_PERCPU_ARRAY = 6,
    BPF_MAP_TYPE_LRU_HASH = 9,
    BPF_MAP_TYPE_RINGBUF = 27,
};

enum {
    BPF_ANY = 0,
    BPF_NOEXIST = 1,
    RING_SIZE = 1 << 20,
};

static __always_inline void count_event(void *global, __u32 key)
{
    __u64 *count = bpf_map_lookup_elem(global, &key);
    if (count)
        __sync_fetch_and_add(count, 1);
}

static __always_inline __u64 *pid_counters(void *map, __u64 *empty, __u32 value_size)
{
    __u32 tgid = (__u32)(bpf_get_current_pid_tgid() >> 32);
    if (!tgid)
        return 0;

    __u64 *counts = bpf_map_lookup_elem(map, &tgid);
    if (!counts) {
        __builtin_memset(empty, 0, value_size);
        bpf_map_update_elem(map, &tgid, empty, BPF_NOEXIST);
        // A concurrent thread may have created the slot first.
        counts = bpf_map_lookup_elem(map, &tgid);
    }
    return counts;
}

static __always_inline void emit_pid_event(void *events, unsigned char action, unsigned char error)
{
    struct nd_pid_event *event = bpf_ringbuf_reserve(events, sizeof(*event), 0);
    if (!event)
        return;

    __builtin_memset(event, 0, sizeof(*event));
    event->time = bpf_ktime_get_ns();
    event->tgid = (__u32)(bpf_get_current_pid_tgid() >> 32);
    event->action = action;
    event->error = error;
    bpf_ringbuf_submit(event, 0);
}

#endif
